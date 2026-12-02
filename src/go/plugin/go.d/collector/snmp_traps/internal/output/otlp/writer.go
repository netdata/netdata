// SPDX-License-Identifier: GPL-3.0-or-later

package otlp

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	collogpb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logpb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/model"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output"
)

const (
	defaultOTLPEndpoint       = "http://127.0.0.1:4317"
	defaultOTLPRequestTimeout = 5 * time.Second
	defaultOTLPFlushInterval  = 200 * time.Millisecond
	defaultOTLPBatchSize      = 512
	defaultOTLPQueueCapacity  = 10000
	otlpServiceName           = "netdata-snmptrap"
)

var errNilEntry = errors.New("nil trap entry")

type Config struct {
	Endpoint       string
	Headers        map[string]string
	RequestTimeout string
	FlushInterval  string
	BatchSize      int
	QueueCapacity  int
}

type Policy struct {
	target         string
	insecure       bool
	headers        metadata.MD
	requestTimeout time.Duration
	flushInterval  time.Duration
	batchSize      int
	queueCapacity  int
}

type otlpEndpoint struct {
	target   string
	insecure bool
}

const remoteShutdownBudget = 5 * time.Second

type ShutdownSummary struct {
	Rejected    uint64
	Unsent      uint64
	Unconfirmed uint64
}

type Options struct {
	Authoritative  bool
	Report         output.OutcomeReporter
	ReportShutdown func(ShutdownSummary)
}

type Writer struct {
	client collogpb.LogsServiceClient
	conn   *grpc.ClientConn

	queue      chan *model.TrapEntry
	flushCh    chan chan error
	shutdownCh chan struct{}
	doneCh     chan struct{}

	headers        metadata.MD
	requestTimeout time.Duration
	flushInterval  time.Duration
	batchSize      int
	jobName        string
	report         output.OutcomeReporter
	reportShutdown func(ShutdownSummary)
	authoritative  bool

	mu            sync.Mutex
	started       bool
	closed        bool
	cancelExport  context.CancelCauseFunc
	shutdownTimer *time.Timer
	closeErr      error
}

var _ output.Writer = (*Writer)(nil)

func Prepare(ctx context.Context, jobName string, policy Policy, opts Options) (*Writer, error) {
	conn, client, err := newOTLPClient(ctx, policy)
	if err != nil {
		return nil, err
	}

	return &Writer{
		client:         client,
		conn:           conn,
		queue:          make(chan *model.TrapEntry, policy.queueCapacity),
		flushCh:        make(chan chan error),
		shutdownCh:     make(chan struct{}),
		doneCh:         make(chan struct{}),
		headers:        policy.headers,
		requestTimeout: policy.requestTimeout,
		flushInterval:  policy.flushInterval,
		batchSize:      policy.batchSize,
		jobName:        jobName,
		report:         opts.Report,
		reportShutdown: opts.ReportShutdown,
		authoritative:  opts.Authoritative,
	}, nil
}

func (w *Writer) Start() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return output.ErrClosed
	}
	if w.started {
		return nil
	}
	w.started = true
	ctx, cancel := context.WithCancelCause(context.Background())
	w.cancelExport = cancel
	go w.worker(ctx)
	return nil
}

func Normalize(cfg Config) (Policy, error) {
	ep, err := parseOTLPEndpoint(cfg.Endpoint)
	if err != nil {
		return Policy{}, fmt.Errorf("otlp.endpoint: %w", err)
	}

	requestTimeout, err := parseOTLPDuration(cfg.RequestTimeout, defaultOTLPRequestTimeout, "otlp.request_timeout")
	if err != nil {
		return Policy{}, err
	}
	flushInterval, err := parseOTLPDuration(cfg.FlushInterval, defaultOTLPFlushInterval, "otlp.flush_interval")
	if err != nil {
		return Policy{}, err
	}

	batchSize := cfg.BatchSize
	if batchSize == 0 {
		batchSize = defaultOTLPBatchSize
	}
	if batchSize < 0 {
		return Policy{}, fmt.Errorf("otlp.batch_size must be positive, got %d", cfg.BatchSize)
	}

	queueCapacity := cfg.QueueCapacity
	if queueCapacity == 0 {
		queueCapacity = defaultOTLPQueueCapacity
	}
	if queueCapacity < 0 {
		return Policy{}, fmt.Errorf("otlp.queue_capacity must be positive, got %d", cfg.QueueCapacity)
	}

	headers, err := buildOTLPMetadata(cfg.Headers)
	if err != nil {
		return Policy{}, err
	}

	return Policy{
		target:         ep.target,
		insecure:       ep.insecure,
		headers:        headers,
		requestTimeout: requestTimeout,
		flushInterval:  flushInterval,
		batchSize:      batchSize,
		queueCapacity:  queueCapacity,
	}, nil
}

func (p Policy) Target() string { return p.target }

func (p Policy) PlaintextRemote() bool { return p.insecure && !targetIsLoopback(p.target) }

func parseOTLPDuration(raw string, fallback time.Duration, name string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", name)
	}
	return d, nil
}

func parseOTLPEndpoint(raw string) (otlpEndpoint, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = defaultOTLPEndpoint
	}

	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return otlpEndpoint{}, err
		}
		var insecureTransport bool
		switch u.Scheme {
		case "http":
			insecureTransport = true
		case "https":
			insecureTransport = false
		default:
			return otlpEndpoint{}, fmt.Errorf("unsupported scheme %q", u.Scheme)
		}
		if u.Host == "" {
			return otlpEndpoint{}, errors.New("missing host")
		}
		if u.Path != "" {
			return otlpEndpoint{}, errors.New("path is not supported for OTLP/gRPC endpoints")
		}
		if u.RawQuery != "" || u.Fragment != "" {
			return otlpEndpoint{}, errors.New("query and fragment are not supported for OTLP/gRPC endpoints")
		}
		if err := validateOTLPTarget(u.Host); err != nil {
			return otlpEndpoint{}, err
		}
		return otlpEndpoint{target: u.Host, insecure: insecureTransport}, nil
	}

	if strings.ContainsAny(raw, "/?#") {
		return otlpEndpoint{}, errors.New("bare endpoint must be host:port")
	}
	if err := validateOTLPTarget(raw); err != nil {
		return otlpEndpoint{}, err
	}
	return otlpEndpoint{target: raw, insecure: true}, nil
}

func targetIsLoopback(target string) bool {
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

func validateOTLPTarget(target string) error {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return fmt.Errorf("endpoint must be host:port: %w", err)
	}
	if host == "" || port == "" {
		return errors.New("endpoint must include host and port")
	}
	return nil
}

func buildOTLPMetadata(headers map[string]string) (metadata.MD, error) {
	if len(headers) == 0 {
		return nil, nil
	}
	normalized := make(map[string]string, len(headers))
	for key, value := range headers {
		k := strings.ToLower(strings.TrimSpace(key))
		if err := validateOTLPMetadataKey(k); err != nil {
			return nil, fmt.Errorf("otlp.headers[%q]: %w", key, err)
		}
		normalized[k] = value
	}
	return metadata.New(normalized), nil
}

func validateOTLPMetadataKey(key string) error {
	if key == "" {
		return errors.New("header name is empty")
	}
	if strings.HasPrefix(key, "grpc-") {
		return errors.New("grpc-* metadata headers are reserved")
	}
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return fmt.Errorf("invalid metadata header character %q", r)
	}
	return nil
}

func newOTLPClient(ctx context.Context, cfg Policy) (*grpc.ClientConn, collogpb.LogsServiceClient, error) {
	var creds credentials.TransportCredentials
	if cfg.insecure {
		creds = insecure.NewCredentials()
	} else {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}

	conn, err := grpc.NewClient(cfg.target, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, nil, fmt.Errorf("create OTLP gRPC client: %w", err)
	}
	if err := waitForOTLPReady(ctx, conn, cfg.requestTimeout); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}

	client := collogpb.NewLogsServiceClient(conn)
	rejected, err := otlpExport(ctx, client, cfg.headers, cfg.requestTimeout, &collogpb.ExportLogsServiceRequest{})
	if err != nil || rejected != 0 {
		_ = conn.Close()
		if err == nil {
			err = fmt.Errorf("unexpected OTLP preflight rejection count %d", rejected)
		}
		return nil, nil, fmt.Errorf("OTLP preflight export: %w", err)
	}
	return conn, client, nil
}

func waitForOTLPReady(ctx context.Context, conn *grpc.ClientConn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn.Connect()
	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if state == connectivity.Shutdown {
			return errors.New("OTLP gRPC connection shut down")
		}
		if !conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("OTLP gRPC connection not ready: %w", ctx.Err())
		}
	}
}

func otlpExport(
	ctx context.Context,
	client collogpb.LogsServiceClient,
	headers metadata.MD,
	timeout time.Duration,
	req *collogpb.ExportLogsServiceRequest,
) (uint64, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if len(headers) > 0 {
		ctx = metadata.NewOutgoingContext(ctx, headers.Copy())
	}

	resp, err := client.Export(ctx, req)
	if err != nil {
		return 0, err
	}
	// Partial success acknowledges the request even when some records were
	// rejected. Retrying it can duplicate records the server already accepted.
	return uint64(max(0, resp.GetPartialSuccess().GetRejectedLogRecords())), nil
}

type pendingBatch struct {
	entries     []*model.TrapEntry
	reported    uint64
	unconfirmed uint64
}

func (b *pendingBatch) reset() {
	clear(b.entries)
	b.entries = b.entries[:0]
	b.reported = 0
	b.unconfirmed = 0
}

func (w *Writer) worker(ctx context.Context) {
	var batch pendingBatch
	var summary ShutdownSummary
	var closeErr error
	var activeReplyCh chan error

	defer func() {
		if v := recover(); v != nil {
			closeErr = fmt.Errorf("SNMP trap OTLP writer panic: %v", v)
			w.mu.Lock()
			w.closed = true
			w.mu.Unlock()
			w.abandonPending(&batch, &summary, output.StageWorker, closeErr)
			if activeReplyCh != nil {
				activeReplyCh <- closeErr
			}
		}
		w.finish(closeErr, summary)
	}()

	// The configured limit is a ceiling. Grow the batch as records arrive.
	batch.entries = make([]*model.TrapEntry, 0, min(w.batchSize, defaultOTLPBatchSize))
	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	for !w.shuttingDown() {
		queueCh := w.queue
		if len(batch.entries) >= w.batchSize {
			queueCh = nil
		}

		select {
		case entry := <-queueCh:
			batch.entries = append(batch.entries, entry)
			if len(batch.entries) >= w.batchSize {
				_ = w.exportPending(ctx, &batch, &summary, false)
			}
		case <-ticker.C:
			_ = w.exportPending(ctx, &batch, &summary, false)
		case replyCh := <-w.flushCh:
			activeReplyCh = replyCh
			replyCh <- w.drainQueue(ctx, &batch, &summary)
			activeReplyCh = nil
		case <-w.shutdownCh:
		}
	}

	closeErr = w.drainQueue(ctx, &batch, &summary)
	if cause := context.Cause(ctx); cause != nil {
		closeErr = cause
	}
	if len(batch.entries) != 0 || len(w.queue) != 0 {
		w.abandonPending(&batch, &summary, output.StageExport, closeErr)
	}
}

func (w *Writer) Write(entry *model.TrapEntry) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return output.ErrClosed
	}
	if !w.started {
		return output.ErrNotStarted
	}
	select {
	case w.queue <- entry:
		return nil
	default:
		return output.ErrQueueFull
	}
}

func (w *Writer) Flush() error {
	w.mu.Lock()
	closed, started := w.closed, w.started
	w.mu.Unlock()
	if closed {
		return output.ErrClosed
	}
	if !started {
		return output.ErrNotStarted
	}

	replyCh := make(chan error, 1)
	select {
	case w.flushCh <- replyCh:
		return <-replyCh
	case <-w.shutdownCh:
		return output.ErrClosed
	case <-w.doneCh:
		return output.ErrClosed
	}
}

// BeginShutdown seals admission and starts the remote budget. Close joins the
// worker, so a coordinator can finish the local journal during the same budget.
func (w *Writer) BeginShutdown() {
	w.beginShutdown(remoteShutdownBudget)
}

func (w *Writer) beginShutdown(budget time.Duration) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	if w.started {
		cancel := w.cancelExport
		w.shutdownTimer = time.AfterFunc(budget, func() { cancel(context.DeadlineExceeded) })
	}
	close(w.shutdownCh)
	started := w.started
	w.mu.Unlock()
	if !started {
		w.finish(nil, ShutdownSummary{})
	}
}

func (w *Writer) Close() error {
	w.BeginShutdown()
	<-w.doneCh
	return w.closeErr
}

func (w *Writer) finish(err error, summary ShutdownSummary) {
	if w.conn != nil {
		if closeErr := w.conn.Close(); err == nil {
			err = closeErr
		}
	}
	w.mu.Lock()
	if w.shutdownTimer != nil {
		w.shutdownTimer.Stop()
	}
	if w.cancelExport != nil {
		w.cancelExport(nil)
	}
	w.queue = nil
	w.closeErr = err
	w.mu.Unlock()
	defer close(w.doneCh)
	if w.reportShutdown != nil && summary != (ShutdownSummary{}) {
		w.reportShutdown(summary)
	}
}

func (w *Writer) shuttingDown() bool {
	select {
	case <-w.shutdownCh:
		return true
	default:
		return false
	}
}

func (w *Writer) drainQueue(ctx context.Context, batch *pendingBatch, summary *ShutdownSummary) error {
	var firstErr error
	for ctx.Err() == nil {
		if len(batch.entries) >= w.batchSize {
			if err := w.exportPending(ctx, batch, summary, true); firstErr == nil {
				firstErr = err
			}
			continue
		}
		select {
		case entry := <-w.queue:
			batch.entries = append(batch.entries, entry)
		default:
			err := w.exportPending(ctx, batch, summary, w.shuttingDown())
			if firstErr == nil {
				firstErr = err
			}
			return firstErr
		}
	}
	return context.Cause(ctx)
}

func (w *Writer) exportPending(
	ctx context.Context,
	batch *pendingBatch,
	summary *ShutdownSummary,
	discardOnError bool,
) error {
	count := uint64(len(batch.entries))
	if count == 0 {
		return nil
	}
	if err := context.Cause(ctx); err != nil {
		return err
	}
	req, err := buildOTLPExportRequest(w.jobName, batch.entries)
	if err == nil {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		var rejected uint64
		batch.unconfirmed = count
		rejected, err = otlpExport(ctx, w.client, w.headers, w.requestTimeout, req)
		if err == nil {
			rejected = min(rejected, count)
			if rejected != 0 {
				err = fmt.Errorf("OTLP rejected %d log records", rejected)
				w.reportFailures(rejected-min(rejected, batch.reported), output.StageExport, err)
				if w.shuttingDown() {
					summary.Rejected += rejected
				}
			}
			batch.reset()
			return err
		}
	}

	w.reportFailures(count-batch.reported, output.StageExport, err)
	batch.reported = count
	if discardOnError || w.shuttingDown() && ctx.Err() != nil {
		if w.shuttingDown() {
			summary.Unconfirmed += batch.unconfirmed
			summary.Unsent += count - batch.unconfirmed
		}
		batch.reset()
	}
	return err
}

func (w *Writer) abandonPending(batch *pendingBatch, summary *ShutdownSummary, stage output.Stage, err error) {
	pending := uint64(len(batch.entries)) + uint64(len(w.queue))
	w.reportFailures(pending-batch.reported, stage, err)
	summary.Unconfirmed += batch.unconfirmed
	summary.Unsent += pending - batch.unconfirmed
}

func (w *Writer) reportFailures(count uint64, stage output.Stage, err error) {
	if count == 0 {
		return
	}
	w.report.Report(output.Outcome{
		Backend:       output.BackendOTLP,
		Stage:         stage,
		FailedEntries: count,
		Err:           err,
		Authoritative: w.authoritative,
	})
}

func buildOTLPExportRequest(jobName string, entries []*model.TrapEntry) (*collogpb.ExportLogsServiceRequest, error) {
	records := make([]*logpb.LogRecord, 0, len(entries))
	for _, entry := range entries {
		record, err := trapEntryToOTLPLogRecord(entry)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return &collogpb.ExportLogsServiceRequest{
		ResourceLogs: []*logpb.ResourceLogs{{
			Resource: &resourcepb.Resource{
				Attributes: []*commonpb.KeyValue{
					otlpKVString("service.name", otlpServiceName),
					otlpKVString("service.instance.id", jobName),
				},
			},
			ScopeLogs: []*logpb.ScopeLogs{{
				LogRecords: records,
			}},
		}},
	}, nil
}

func trapEntryToOTLPLogRecord(entry *model.TrapEntry) (*logpb.LogRecord, error) {
	if entry == nil {
		return nil, errNilEntry
	}

	ts := uint64(0)
	if entry.ReceivedRealtimeUsec > 0 {
		ts = uint64(entry.ReceivedRealtimeUsec) * 1000
	}
	sevNum, sevText, severitySlug := otlpSeverity(entry.Severity)

	return &logpb.LogRecord{
		TimeUnixNano:         ts,
		ObservedTimeUnixNano: ts,
		SeverityNumber:       sevNum,
		SeverityText:         sevText,
		Body:                 otlpStringValue(entry.Message),
		EventName:            otlpEventName(entry),
		Attributes:           otlpTrapAttributes(entry, severitySlug),
	}, nil
}

func otlpSeverity(severity model.Severity) (logpb.SeverityNumber, string, string) {
	switch severity {
	case "emerg":
		return logpb.SeverityNumber_SEVERITY_NUMBER_FATAL, "FATAL", "emerg"
	case "alert":
		return logpb.SeverityNumber_SEVERITY_NUMBER_ERROR3, "ERROR3", "alert"
	case "crit":
		return logpb.SeverityNumber_SEVERITY_NUMBER_ERROR2, "ERROR2", "crit"
	case "err":
		return logpb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR", "err"
	case "warning":
		return logpb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN", "warning"
	case "info":
		return logpb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO", "info"
	case "debug":
		return logpb.SeverityNumber_SEVERITY_NUMBER_DEBUG, "DEBUG", "debug"
	default:
		return logpb.SeverityNumber_SEVERITY_NUMBER_INFO2, "INFO2", "notice"
	}
}

func otlpEventName(entry *model.TrapEntry) string {
	if entry.ReportType == model.ReportTypeDedupSummary {
		return "snmp.trap.deduplication_summary"
	}
	if entry.ReportType == model.ReportTypeDecodeError {
		return "snmp.trap.decode_error"
	}
	cat := string(entry.Category)
	if cat == "" {
		cat = "unknown"
	}
	return "snmp.trap." + cat
}

func otlpTrapAttributes(entry *model.TrapEntry, severitySlug string) []*commonpb.KeyValue {
	reportType := string(entry.ReportType)
	if reportType == "" {
		reportType = string(model.ReportTypeTrap)
	}

	attrs := []*commonpb.KeyValue{
		otlpKVString("snmp.trap.report_type", reportType),
	}

	if entry.ReportType != model.ReportTypeDedupSummary {
		sourceIP := entry.SourceIP
		if sourceIP == "" {
			sourceIP = entry.SourceUDPPeer
		}
		udpPeer := entry.SourceUDPPeer
		if udpPeer == "" {
			udpPeer = entry.SourceIP
		}
		attrs = append(attrs, otlpKVString("network.peer.address", udpPeer))
		attrs = append(attrs, otlpKVString("snmp.source.ip", sourceIP))
		attrs = appendStringAttr(attrs, "snmp.version", string(entry.SnmpVersion))
		attrs = appendStringAttr(attrs, "snmp.trap.oid", entry.TrapOID)
		attrs = appendStringAttr(attrs, "snmp.trap.name", entry.TrapName)
		category := string(entry.Category)
		if category == "" {
			category = "unknown"
		}
		attrs = append(attrs, otlpKVString("snmp.trap.category", category))
		attrs = append(attrs, otlpKVString("snmp.trap.severity", severitySlug))
		attrs = appendStringAttr(attrs, "snmp.trap.pdu_type", string(entry.PduType))
		attrs = appendStringAttr(attrs, "snmp.source.reverse_dns", entry.ReverseDNS)
		attrs = appendStringAttr(attrs, "snmp.device.hostname", entry.DeviceHostname)
		attrs = appendStringAttr(attrs, "snmp.device.vendor", entry.DeviceVendor)
		attrs = appendStringAttr(attrs, "netdata.nidl.node", entry.SourceVnodeID)
		attrs = appendStringAttr(attrs, "netdata.topology.interface", entry.TopologyInterface)
		attrs = appendStringAttr(attrs, "netdata.topology.neighbors", entry.TopologyNeighbors)
	}
	if entry.DecodeError != nil {
		appendDecodeErrorOTLPAttributes(&attrs, entry.DecodeError)
	}

	if entry.SummaryCounts != nil {
		attrs = append(attrs,
			otlpKVInt("snmp.trap.suppressed_count", entry.SummaryCounts.TotalSuppressed),
			otlpKVInt("snmp.trap.suppressed_fingerprints", entry.SummaryCounts.Fingerprints),
			otlpKVInt("snmp.trap.report_period_sec", entry.SummaryCounts.PeriodSec),
		)
	}

	if v := otlpVarbindsValue(entry); v != nil {
		attrs = append(attrs, &commonpb.KeyValue{Key: "snmp.varbinds", Value: v})
	}

	for _, key := range output.SortedLabelKeys(nil, entry.Labels) {
		val := entry.Labels[key]
		attrs = append(attrs, otlpKVString("trap."+strings.ToLower(key), val))
	}

	return attrs
}

func appendDecodeErrorOTLPAttributes(attrs *[]*commonpb.KeyValue, info *model.DecodeErrorInfo) {
	*attrs = appendStringAttr(*attrs, "snmp.trap.decode_error.kind", info.Kind)
	*attrs = appendStringAttr(*attrs, "snmp.trap.decode_error.message", info.Error)
	*attrs = append(*attrs, otlpKVInt("snmp.trap.packet_size", int64(info.PacketSize)))
	*attrs = appendStringAttr(*attrs, "snmp.trap.packet_sha256", info.PacketSHA256)
	if info.SourceUDPPort > 0 {
		*attrs = append(*attrs, otlpKVInt("network.peer.port", int64(info.SourceUDPPort)))
	}
	*attrs = appendStringAttr(*attrs, "netdata.trap.listener", info.Listener)
	*attrs = appendStringAttr(*attrs, "snmp.engine_id", info.EngineID)
}

func appendStringAttr(attrs []*commonpb.KeyValue, key, val string) []*commonpb.KeyValue {
	if val == "" {
		return attrs
	}
	return append(attrs, otlpKVString(key, val))
}

func otlpVarbindsValue(entry *model.TrapEntry) *commonpb.AnyValue {
	if entry.DecodeError != nil {
		info := entry.DecodeError
		values := []*commonpb.KeyValue{
			otlpKVString("kind", info.Kind),
			otlpKVString("error", info.Error),
			otlpKVInt("packet_size", int64(info.PacketSize)),
			otlpKVString("packet_sha256", info.PacketSHA256),
		}
		if info.SourceUDPPort > 0 {
			values = append(values, otlpKVInt("source_udp_port", int64(info.SourceUDPPort)))
		}
		if info.Listener != "" {
			values = append(values, otlpKVString("listener", info.Listener))
		}
		if info.SnmpVersion != "" {
			values = append(values, otlpKVString("snmp_version", info.SnmpVersion))
		}
		if info.EngineID != "" {
			values = append(values, otlpKVString("engine_id", info.EngineID))
		}
		return otlpKVListValue(values)
	}

	if entry.SummaryCounts != nil {
		sc := entry.SummaryCounts
		values := []*commonpb.KeyValue{
			otlpKVInt("total_suppressed", sc.TotalSuppressed),
			otlpKVInt("period_sec", sc.PeriodSec),
			otlpKVInt("fingerprints", sc.Fingerprints),
		}
		if len(sc.ByTrap) > 0 {
			keys := make([]string, 0, len(sc.ByTrap))
			for key := range sc.ByTrap {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			byTrap := make([]*commonpb.KeyValue, 0, len(keys))
			for _, key := range keys {
				byTrap = append(byTrap, otlpKVInt(key, sc.ByTrap[key]))
			}
			values = append(values, otlpKV("by_trap", otlpKVListValue(byTrap)))
		}
		return otlpKVListValue(values)
	}

	if len(entry.Varbinds) == 0 {
		return nil
	}
	// Keep occurrence state local so the compiler can keep the common small map
	// on the stack; a stateful projector adds a heap allocation per record.
	seenKeys := make(map[string]int)
	values := make([]*commonpb.KeyValue, 0, len(entry.Varbinds))
	for _, vb := range entry.Varbinds {
		key, ok := output.VarbindKey(vb)
		if !ok {
			continue
		}
		seenKeys[key]++
		key = output.NumberedVarbindKey(key, seenKeys[key])
		projected := output.ProjectVarbind(key, vb)
		fields := []*commonpb.KeyValue{
			otlpKVString("oid", projected.OID),
			otlpKVString("type", string(projected.Type)),
			otlpKV("value", otlpAnyValue(projected.Value)),
		}
		if projected.Enum != "" {
			fields = append(fields, otlpKVString("enum", projected.Enum))
		}
		values = append(values, otlpKV(projected.Key, otlpKVListValue(fields)))
	}
	if len(values) == 0 {
		return nil
	}
	return otlpKVListValue(values)
}

func otlpKVString(key, val string) *commonpb.KeyValue {
	return otlpKV(key, otlpStringValue(val))
}

func otlpKVInt(key string, val int64) *commonpb.KeyValue {
	return otlpKV(key, &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: val}})
}

func otlpKV(key string, val *commonpb.AnyValue) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: val}
}

func otlpStringValue(val string) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: val}}
}

func otlpKVListValue(values []*commonpb.KeyValue) *commonpb.AnyValue {
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: values}}}
}

func otlpAnyValue(val output.CanonicalValue) *commonpb.AnyValue {
	switch val.Kind {
	case output.ValueNull:
		return &commonpb.AnyValue{}
	case output.ValueString:
		return otlpStringValue(val.String)
	case output.ValueInt64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: val.Int64}}
	case output.ValueUint64:
		if val.Uint64 <= math.MaxInt64 {
			return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(val.Uint64)}}
		}
		return otlpStringValue(strconv.FormatUint(val.Uint64, 10))
	case output.ValueFloat64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: val.Float64}}
	case output.ValueBool:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: val.Bool}}
	case output.ValueBytes:
		return otlpStringValue(hex.EncodeToString(val.Bytes))
	default:
		return &commonpb.AnyValue{}
	}
}
