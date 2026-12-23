// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"iter"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// SQL Server can write a blocked process report for every session that waits for a lock longer than its setting
// "blocked process threshold", and again after every further threshold. An Extended Events session of the operator
// keeps them in files. They fill the gaps of the session history.

const (
	// reportedRound is the time that one sample made from reports stands for, unless the threshold is longer.
	reportedRound = 10 * time.Second
	// reportSettleTime is how long after a gap and the dispatch latency of the event session its events are in the files.
	reportSettleTime = 10 * time.Second

	reportReadTimeout  = 30 * time.Second
	reportReadMaxBytes = 256 << 20
	// maxClockDifference is how much longer a gap can be on one clock than on the other. A sample reads the clock of the
	// server up to 5 seconds after the one of the Agent.
	maxClockDifference = 6 * time.Second

	// ReportReadMaxGaps is how many gaps one statement selects.
	ReportReadMaxGaps = 50
)

// ReportGap is an open gap, with what a fill has stored for it that did not come to its end.
type ReportGap struct {
	sessionhistory.Gap
	// A later sample can outlive an earlier one. Only the marker for this
	// particular ID proves that the sample was committed.
	stored     []reportMarker // sorted by the server time that identifies each round
	lost       bool
	unfinished map[string]int // rows without a final marker, by attempt
}

type reportMarker struct {
	id              string
	first, at       time.Time
	sessions, heads int
}

// ReportGaps finds the rows that interrupted fills have stored for the gaps.
func ReportGaps(
	gaps []sessionhistory.Gap,
	reported iter.Seq2[sessionhistory.StoredSession, error],
) ([]ReportGap, error) {
	found := make([]ReportGap, len(gaps))
	byPrefix := make(map[string]*ReportGap, len(gaps))
	for i, gap := range gaps {
		found[i] = ReportGap{
			Gap:        gap,
			unfinished: make(map[string]int),
		}
		byPrefix[gap.SampleIDPrefix()] = &found[i]
	}
	for row, err := range reported {
		if err != nil {
			return nil, err
		}
		id := row.Sample.ID
		prefix := id[:strings.LastIndexByte(id, '-')+1]
		gap := byPrefix[prefix]
		switch {
		case gap == nil:
		case row.Session.ID == 0: // the row of the sample, which is the last one
			if gap.unfinished[id] != row.StoredSessions {
				gap.lost = true
			}
			delete(gap.unfinished, id)
			round, _, _ := strings.Cut(id, "_")
			first, _, hasStart := strings.Cut(round[len(prefix):], ".")
			start, err := strconv.ParseInt(first, 36, 64)
			// Old markers recorded only the last event. Treat the whole
			// preceding interval as potentially already published.
			from := gap.ServerFrom
			if hasStart && err == nil && start <= row.ServerTime.UnixMicro() {
				from = time.UnixMicro(start)
			}
			gap.stored = append(gap.stored, reportMarker{
				id:       round,
				first:    from,
				at:       row.ServerTime,
				sessions: row.Sessions,
				heads:    row.Heads,
			})
		default:
			gap.unfinished[id]++
		}
	}
	for i := range found {
		markers := found[i].stored
		slices.SortFunc(markers, func(a, b reportMarker) int { return a.at.Compare(b.at) })
		found[i].stored = slices.CompactFunc(markers, func(a, b reportMarker) bool { return a.id == b.id })
	}
	return found, nil
}

// NotFilled closes the gap without reading reports.
func (g *ReportGap) NotFilled(reason string) GapFill {
	fill := GapFill{
		Gap: g.Gap,
	}
	fill.Gap.Samples, fill.Reason = len(g.stored), reason
	fill.Result = sessionhistory.GapNotFilled
	if len(g.stored) > 0 {
		fill.Result = sessionhistory.GapIncomplete
	}
	return fill
}

// GapFill closes a gap with the samples that are still to store for it, in order of time.
type GapFill struct {
	sessionhistory.Gap
	Samples []ReportSample
}

type ReportSample struct {
	sessionhistory.Sample
	Sessions []sessionhistory.Session
}

// GapFiller fills gaps of the session history with blocked process reports.
type GapFiller struct {
	db           *sql.DB
	serverInfo   ServerInfoFunc
	eventSession string
	maxBytes     int // of reports for one Fill
}

func NewGapFiller(db *sql.DB, serverInfo ServerInfoFunc, eventSession string) *GapFiller {
	return &GapFiller{
		db:           db,
		serverInfo:   serverInfo,
		eventSession: eventSession,
		maxBytes:     reportReadMaxBytes,
	}
}

// Fill reads the reports for gaps, which are in order of time. It waits until SQL Server has written the events of
// the last one to its files. It returns at least the first gap, and leaves out those that it did not come to. After an
// error a later try can succeed.
func (f *GapFiller) Fill(ctx context.Context, gaps []ReportGap) ([]GapFill, error) {
	// One connection for all reads: a new one can reach another server.
	conn, err := f.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("connecting: %w", err)
	}
	defer func() { _ = conn.Close() }()
	reader := reportReader{
		db:           conn,
		eventSession: f.eventSession,
		maxBytes:     f.maxBytes,
	}

	gaps = gaps[:min(len(gaps), ReportReadMaxGaps)]
	server, err := reader.readServer(ctx, f.serverInfo)
	if err != nil {
		return nil, fmt.Errorf("reading the state of the server: %w", err)
	}
	var fills []GapFill
	var readable []ReportGap
	for _, gap := range gaps {
		if gap.Server.Name == server.Name {
			readable = append(readable, gap)
		} else {
			fills = append(fills, gap.NotFilled("the job reaches another server now"))
		}
	}
	if len(readable) == 0 {
		return fills, nil
	}

	notFilled := func(reason string) []GapFill {
		for _, gap := range readable {
			fills = append(fills, gap.NotFilled(reason))
		}
		return fills
	}

	source, reason, err := reader.readSource(ctx, server)
	if err != nil {
		return nil, fmt.Errorf("reading the event session: %w", err)
	}
	if reason != "" {
		return notFilled(reason), nil
	}
	written := readable[len(readable)-1].ServerTo.Add(source.latency + reportSettleTime)
	if wait := written.Sub(server.now); wait > 0 && source.currentFile != "" {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	read, err := reader.readReports(ctx, source.target, readable)
	if err != nil {
		return nil, fmt.Errorf("reading the event files: %w", err)
	}

	// Recheck after the read. SQL Server can drop events and delete the oldest file at any time.
	target := source.target
	source, reason, err = reader.readSource(ctx, server)
	if err != nil {
		return nil, fmt.Errorf("reading the event session again: %w", err)
	}
	if reason != "" {
		return notFilled(reason), nil
	}
	if target != source.target {
		return notFilled("the event file target changed during the read"), nil
	}
	if err := reader.readCoverage(ctx, source, readable[0].ServerFrom); err != nil {
		return nil, fmt.Errorf("listing the event files: %w", err)
	}
	names, err := reader.readDatabaseNames(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading database names: %w", err)
	}
	for _, gap := range readable {
		fill, err := source.fill(ctx, gap, read, names)
		if err != nil {
			return nil, err
		}
		fills = append(fills, fill)
		// An unordered, truncated result proves nothing about the later gaps.
		// Leave them open for a fresh read without this gap.
		if read.stopped != "" {
			break
		}
	}
	return fills, nil
}

// reportReader makes the reads of one fill.
type reportReader struct {
	db           Queryer // a single connection
	eventSession string
	maxBytes     int
}

func (f *reportReader) readServer(ctx context.Context, serverInfo ServerInfoFunc) (sampledServer, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readSampledServer(ctx, f.db, serverInfo)
}

func (f *reportReader) readDatabaseNames(ctx context.Context) (map[int]string, error) {
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return readDatabaseNames(ctx, f.db)
}

// reportSource is the event session and the evidence available about its coverage.
type reportSource struct {
	server      sampledServer
	serverStart time.Time
	target      mssqlXEventReadTarget

	latency     time.Duration
	filtered    bool // the event has a predicate
	flushesLate bool // events can stay in memory until its buffer is full
	started     time.Time
	dropped     int64  // events since it was started
	currentFile string // empty when the event session does not run

	filesFrom time.Time // the files have every event since then
}

// readSource returns the event session, or the reason why there are no reports to read.
func (f *reportReader) readSource(ctx context.Context, server sampledServer) (*reportSource, string, error) {
	switch {
	case server.info.AzureSQLDatabase:
		return nil, "this is not supported on Azure SQL Database", nil
	case server.info.MajorVersion < 14 && !server.info.AzureSQLManagedInstance:
		return nil, "it needs SQL Server 2017 or later", nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	source := &reportSource{
		server: server,
	}
	var latencyMs, dropped sql.NullInt64
	var file, target sql.NullString
	var hasEvent bool
	var started sql.NullTime
	err := f.db.QueryRowContext(
		ctx,
		server.info.sessionQueries().blockedProcessSession,
		sql.Named("sessionName", f.eventSession),
	).Scan(&source.serverStart, &latencyMs, &file, &hasEvent, &source.filtered, &started, &dropped, &target)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Sprintf("there is no event session %q", f.eventSession), nil
	case err != nil:
		return nil, "", err
	case !hasEvent:
		return nil, fmt.Sprintf("the event session %q has no event blocked_process_report", f.eventSession), nil
	}
	source.target = eventFileReadTarget(file.String)
	if source.target.filePath == "" {
		return nil, fmt.Sprintf("the event session %q writes no event file", f.eventSession), nil
	}
	source.latency = milliseconds(latencyMs.Int64)
	source.flushesLate = latencyMs.Int64 == 0
	source.started, source.dropped = started.Time.UTC(), dropped.Int64
	if started.Valid {
		source.currentFile = eventFileName.FindString(target.String)
	}
	return source, "", nil
}

const queryBlockedProcessSession = `
SELECT
  %s,
  ses.max_dispatch_latency,
  (SELECT TOP (1) CONVERT(nvarchar(2048), fld.value)
    FROM sys.server_event_session_targets AS tgt
    INNER JOIN sys.server_event_session_fields AS fld
      ON fld.event_session_id = tgt.event_session_id AND fld.object_id = tgt.target_id
    WHERE tgt.event_session_id = ses.event_session_id AND tgt.name = N'event_file' AND fld.name = N'filename'),
  CASE WHEN EXISTS (
    SELECT * FROM sys.server_event_session_events AS e
    WHERE e.event_session_id = ses.event_session_id AND e.name = N'blocked_process_report'
  ) THEN 1 ELSE 0 END,
  CASE WHEN EXISTS (
    SELECT * FROM sys.server_event_session_events AS e
    WHERE e.event_session_id = ses.event_session_id AND e.name = N'blocked_process_report' AND e.predicate IS NOT NULL
  ) THEN 1 ELSE 0 END,
  %s,
  CONVERT(bigint, x.dropped_event_count) + x.dropped_buffer_count,
  (SELECT TOP (1) CONVERT(nvarchar(max), t.target_data)
    FROM sys.dm_xe_session_targets AS t
    WHERE t.event_session_address = x.address AND t.target_name = N'event_file')
FROM sys.server_event_sessions AS ses
CROSS JOIN sys.dm_os_sys_info AS i
LEFT JOIN sys.dm_xe_sessions AS x ON x.name = ses.name
WHERE ses.name = @sessionName;
`

// eventFileName matches the end of the name that SQL Server gives an event file. The number is the time of its
// creation in units of 100 ns since 1601, in UTC.
var eventFileName = regexp.MustCompile(`_0_([0-9]{18})\.xel`)

// eventFileCreated returns when an event file was created, or the zero time.
func eventFileCreated(name string) time.Time {
	match := eventFileName.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}
	}
	ticks, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return time.Time{}
	}
	const ticksPerSecond, secondsTo1970 = 10_000_000, 11_644_473_600
	return time.Unix(ticks/ticksPerSecond-secondsTo1970, ticks%ticksPerSecond*100).UTC()
}

const queryEventFileNames = `
SELECT DISTINCT file_name FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL);
`

// readCoverage finds the oldest file of the event session. SQL Server deletes the oldest file first.
func (f *reportReader) readCoverage(ctx context.Context, source *reportSource, from time.Time) error {
	source.filesFrom = eventFileCreated(source.currentFile)
	if source.currentFile == "" || !source.filesFrom.After(from) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	return sessionReader{
		db: f.db,
	}.query(ctx, func(rows *sql.Rows) error {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		created := eventFileCreated(name)
		if source.target.wrote(name) && !created.IsZero() && created.Before(source.filesFrom) {
			source.filesFrom = created
		}
		return nil
	}, queryEventFileNames, sql.Named("filePath", source.target.filePath))
}

// wrote reports whether the file belongs to the event session. The pattern also matches the files of a session whose
// file name starts with the same characters.
func (t mssqlXEventReadTarget) wrote(file string) bool {
	base := file[strings.LastIndexAny(file, `/\`)+1:]
	number, ok := strings.CutPrefix(base, t.filePrefix)
	if !ok {
		return false
	}
	number, ok = strings.CutSuffix(number, ".xel")
	return ok && number != "" && strings.Trim(number, "0123456789") == ""
}

// threshold is the one that applied during the gap or, when that is not known, the one that applies now.
func (s *reportSource) threshold(gap ReportGap) time.Duration {
	if gap.Threshold.Known {
		return gap.Threshold.Duration
	}
	return s.server.threshold.Duration
}

// missing reports detected or unverifiable gaps in coverage. SQL Server reporting is best effort.
func (s *reportSource) missing(gap ReportGap) string {
	clocks := gap.To.Sub(gap.From) - gap.ServerTo.Sub(gap.ServerFrom)
	switch {
	case s.threshold(gap) == 0:
		return "the blocked process threshold is 0, which turns the reports off"
	case s.currentFile == "":
		return "the event session does not run"
	case s.started.After(gap.ServerFrom):
		return "the event session was started at " + s.started.Format(time.DateTime) + " UTC"
	case s.filesFrom.After(gap.ServerFrom):
		return "the event files go back only to " + s.filesFrom.Format(time.DateTime) + " UTC"
	case s.dropped > 0:
		return "the event session has dropped events"
	case s.flushesLate:
		return "the event session has no limit for its dispatch latency, so events can still be in memory"
	case s.filtered:
		return "the event session has a filter for the reports"
	case !gap.Threshold.Known:
		return "the blocked process threshold was changed, or it is not known what it was"
	case clocks.Abs() > maxClockDifference:
		return "the clock of the Agent or of the server was changed"
	default:
		return ""
	}
}

// blockedProcessReport is one event.
type blockedProcessReport struct {
	at       time.Time
	digest   [sha256.Size]byte
	blocked  reportedProcess
	blocking reportedProcess

	waiter  int
	blocker int // unknownBlocker when SQL Server cannot name it
}

type reportedProcess struct {
	Session        string `xml:"spid,attr"` // empty when SQL Server cannot name it
	Request        string `xml:"sbid,attr"`
	Task           string `xml:"ecid,attr"`
	Status         string `xml:"status,attr"`
	WaitTimeMs     int64  `xml:"waittime,attr"`
	WaitResource   string `xml:"waitresource,attr"`
	LockMode       string `xml:"lockMode,attr"` // only while it waits for a lock
	Application    string `xml:"clientapp,attr"`
	Host           string `xml:"hostname,attr"`
	Login          string `xml:"loginname,attr"`
	IsolationLevel string `xml:"isolationlevel,attr"` // such as "read committed (2)"
	Transactions   int    `xml:"trancount,attr"`
	Transaction    int64  `xml:"xactid,attr"`
	DatabaseID     int    `xml:"currentdb,attr"`
	Database       string `xml:"currentdbname,attr"`
	Query          string `xml:"inputbuf"`
}

// readReports are the reports of all gaps, in order of time.
type readReports struct {
	reports []blockedProcessReport
	damaged map[string]bool // by gap
	stopped string          // which read limit was reached
}

func (f *reportReader) readReports(
	ctx context.Context,
	target mssqlXEventReadTarget,
	gaps []ReportGap,
) (*readReports, error) {
	query := &strings.Builder{}
	query.WriteString(`
SELECT file_name, CAST(timestamp_utc AS datetime2(7)), event_data
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)
WHERE object_name = N'blocked_process_report' AND (`)
	args := []any{sql.Named("filePath", target.filePath)}
	for i, gap := range gaps {
		if i > 0 {
			query.WriteString(" OR ")
		}
		// The server must not parse the XML: that takes a thousand times longer than to send it.
		fmt.Fprintf(query, "CAST(timestamp_utc AS datetime2(7)) BETWEEN @from%d AND @to%d", i, i)
		args = append(
			args,
			sql.Named(fmt.Sprintf("from%d", i), gap.ServerFrom),
			sql.Named(fmt.Sprintf("to%d", i), gap.ServerTo),
		)
	}
	query.WriteString(");")

	read := &readReports{damaged: make(map[string]bool)}
	parser := reportParser{
		texts: make(map[string]string),
	}
	var readBytes int
	errFull := errors.New("enough")
	readCtx, cancel := context.WithTimeout(ctx, reportReadTimeout)
	defer cancel()
	err := sessionReader{
		db: f.db,
	}.query(readCtx, func(rows *sql.Rows) error {
		var file, event string
		var at time.Time
		if err := rows.Scan(&file, &at, &event); err != nil {
			return err
		}
		if len(event) > f.maxBytes-readBytes {
			return errFull
		}
		readBytes += len(event)
		if !target.wrote(file) {
			return nil
		}
		at = at.UTC().Truncate(time.Microsecond)
		report, err := parser.parse(event)
		switch {
		case err != nil:
			for _, gap := range gaps {
				if at.After(gap.ServerFrom) && !at.After(gap.ServerTo) {
					read.damaged[gap.SampleIDPrefix()] = true
				}
			}
		case isBlocker(report.blocker, report.waiter):
			report.at = at
			report.digest = sha256.Sum256([]byte(event))
			read.reports = append(read.reports, report)
		}
		return nil
	}, query.String(), args...)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, errFull):
		read.stopped = "there are too many reports to read all"
	case errors.Is(readCtx.Err(), context.DeadlineExceeded) && readBytes > 0:
		read.stopped = "time ran out while reading the reports"
	default:
		return nil, err
	}
	slices.SortFunc(read.reports, func(a, b blockedProcessReport) int {
		if order := a.at.Compare(b.at); order != 0 {
			return order
		}
		return bytes.Compare(a.digest[:], b.digest[:])
	})
	return read, nil
}

// reportParser keeps one copy of texts that repeat, such as the query of a blocker in the reports of its waiters.
type reportParser struct {
	texts map[string]string
}

// controlCharacters are references that SQL Server writes and XML 1.0 does not allow.
var controlCharacters = regexp.MustCompile(`&#(x0*([0-8bcBC]|[eE]|[fF]|1[0-9a-fA-F])|0*([0-8]|1[124-9]|2[0-9]|3[01]));`)

func (p reportParser) parse(event string) (blockedProcessReport, error) {
	const open, end = "<blocked-process-report", "</blocked-process-report>"
	from := strings.Index(event, open)
	to := strings.LastIndex(event, end)
	if from < 0 || to < from {
		return blockedProcessReport{}, errors.New("no blocked process report")
	}
	text := event[from : to+len(end)]
	for _, stack := range []string{"stackFrames", "executionStack"} { // most of the text
		text = withoutElement(text, stack)
	}
	if strings.Contains(text, "&#") {
		text = controlCharacters.ReplaceAllString(text, " ")
	}
	var parsed struct {
		Blocked  reportedProcess `xml:"blocked-process>process"`
		Blocking reportedProcess `xml:"blocking-process>process"`
	}
	if err := xml.Unmarshal([]byte(text), &parsed); err != nil {
		return blockedProcessReport{}, err
	}
	waiter, err := strconv.Atoi(parsed.Blocked.Session)
	if err != nil || waiter <= 0 {
		return blockedProcessReport{}, errors.New("no blocked session")
	}
	blocker, err := strconv.Atoi(parsed.Blocking.Session)
	if err != nil || blocker == 0 {
		blocker = unknownBlocker
	}
	for _, process := range []*reportedProcess{&parsed.Blocked, &parsed.Blocking} {
		process.Query = strings.TrimSpace(process.Query)
		for _, s := range []*string{
			&process.Session, &process.Request, &process.Task, &process.Status, &process.WaitResource, &process.LockMode,
			&process.Application, &process.Host, &process.Login, &process.IsolationLevel, &process.Database, &process.Query,
		} {
			*s = p.shared(*s)
		}
	}
	return blockedProcessReport{
		blocked:  parsed.Blocked,
		blocking: parsed.Blocking,
		waiter:   waiter,
		blocker:  blocker,
	}, nil
}

func (p reportParser) shared(text string) string {
	if known, ok := p.texts[text]; ok {
		return known
	}
	p.texts[text] = text
	return text
}

func withoutElement(text, name string) string {
	open, end := "<"+name+">", "</"+name+">"
	if !strings.Contains(text, open) {
		return text
	}
	var out strings.Builder
	for {
		from := strings.Index(text, open)
		if from < 0 {
			break
		}
		length := strings.Index(text[from:], end)
		if length < 0 {
			break
		}
		out.WriteString(text[:from])
		text = text[from+length+len(end):]
	}
	out.WriteString(text)
	return out.String()
}

// The first timestamp and the marker's ServerTime bound the reports already
// published. A different set of events can have the same endpoints and counts.
func reportRoundID(prefix string, reports []blockedProcessReport) string {
	h := sha256.New()
	var timestamp [8]byte
	for i := range reports {
		binary.LittleEndian.PutUint64(timestamp[:], uint64(reports[i].at.UnixMicro()))
		h.Write(timestamp[:])
		h.Write(reports[i].digest[:])
	}
	return prefix + strconv.FormatInt(reports[0].at.UnixMicro(), 36) + "." + hex.EncodeToString(h.Sum(nil)[:16])
}

// Never publish a prefix written by a previous attempt. Its ranking can
// differ and its journal timestamps can predate an already issued tail cursor.
func (g *ReportGap) attemptID(round string) string {
	id := round
	for n := 1; g.unfinished[id] > 0; n++ {
		id = round + "_" + strconv.Itoa(n)
	}
	return id
}

// fill makes the samples of a gap and closes it.
func (s *reportSource) fill(
	ctx context.Context,
	gap ReportGap,
	read *readReports,
	databases map[int]string,
) (GapFill, error) {
	fill := GapFill{
		Gap: gap.Gap,
	}
	from, to := gap.ServerFrom, gap.ServerTo
	ahead := gap.To.Sub(gap.ServerTo) // the clock of the Agent
	agentTime := func(t time.Time) time.Time { return earliest(later(t.Add(ahead), gap.From), gap.To) }

	threshold := s.threshold(gap)
	round := max(reportedRound, threshold)
	prefix := gap.SampleIDPrefix()
	markers := gap.stored
	var changed, cut bool
	reports := reportsBetween(read.reports, from, to)
	for len(reports) > 0 {
		// SQL Server looks for blocked processes in rounds and reports all of a round within some milliseconds. A
		// round can come a little early.
		end := reports[0].at.Add(round * 9 / 10)
		for len(markers) > 0 && markers[0].at.Before(reports[0].at) {
			// A committed round is missing from the new read.
			changed = true
			markers = markers[1:]
		}
		n := slices.IndexFunc(reports, func(r blockedProcessReport) bool { return !r.at.Before(end) })
		if n < 0 {
			n = len(reports)
		}
		sample, err := newReportSample(ctx, reports[:n], databases)
		if err != nil {
			return GapFill{}, err
		}
		at := reports[n-1].at
		id := reportRoundID(prefix, reports[:n])
		sample.Time, sample.ServerTime = agentTime(at), at
		sample.Interval = min(round, at.Sub(from))
		reports, from = reports[n:], at
		if sample.Heads > maxSampleSessions {
			cut = true
		}
		// A truncated read can move either edge of a round. A stored
		// interval can overlap several reconstructed rounds. Keep the
		// marker until the new read has crossed its last event.
		if len(markers) > 0 && !markers[0].first.After(at) {
			stored := markers[0]
			if stored.id != id || stored.sessions != sample.Sample.Sessions || stored.heads != sample.Heads {
				changed = true
			}
			if !stored.at.After(at) {
				markers = markers[1:]
			}
			continue
		}
		sample.ID = gap.attemptID(id)
		sample.Server.Name = s.server.Name
		if !at.Before(s.serverStart) {
			sample.Server.Start = s.server.Start // before that it was another instance
		}
		fill.Samples = append(fill.Samples, sample)
	}

	fill.Gap.Samples = len(gap.stored) + len(fill.Samples)
	fill.MinWait = 2 * threshold
	fill.Reason = s.missing(gap)
	switch {
	case fill.Reason != "":
		fill.Result = sessionhistory.GapIncomplete
		if fill.Gap.Samples == 0 && (threshold == 0 || s.currentFile == "") {
			fill.Result = sessionhistory.GapNotFilled
		}
	case read.stopped != "":
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, read.stopped
	case read.damaged[prefix]:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "some reports could not be read"
	case gap.lost:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "some stored sessions are no longer available"
	case changed || len(markers) != 0:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "the reports differ from the interrupted read"
	case cut:
		fill.Result, fill.Reason = sessionhistory.GapIncomplete, "the row limit left out some blockers"
	default:
		fill.Result = sessionhistory.GapComplete
	}
	return fill, nil
}

// reportsBetween returns the reports after from and not after to.
func reportsBetween(reports []blockedProcessReport, from, to time.Time) []blockedProcessReport {
	after := func(t time.Time) int {
		i, _ := slices.BinarySearchFunc(reports, t, func(r blockedProcessReport, t time.Time) int {
			if r.at.After(t) {
				return 1
			}
			return -1
		})
		return i
	}
	start, end := after(from), after(to)
	return reports[start:max(start, end)]
}

// newReportSample makes a sample of the reports of one round: the last one of every waiting task.
func newReportSample(
	ctx context.Context,
	reports []blockedProcessReport,
	databases map[int]string,
) (ReportSample, error) {
	type task struct {
		session     int
		request, id string
	}
	last := make(map[task]*blockedProcessReport)
	for i := range reports {
		r := &reports[i]
		last[task{r.waiter, r.blocked.Request, r.blocked.Task}] = r
	}
	tasks := slices.SortedFunc(maps.Values(last), func(a, b *blockedProcessReport) int {
		return cmp.Or(
			cmp.Compare(b.blocked.WaitTimeMs, a.blocked.WaitTimeMs),
			cmp.Compare(a.waiter, b.waiter),
			strings.Compare(a.blocked.Task, b.blocked.Task),
		)
	})

	bySession := make(map[int]*sessionRow)
	for _, report := range tasks {
		row := bySession[report.waiter]
		if row == nil {
			row = report.blocked.row(report.waiter, databases)
			row.wait = report.blocked.wait()
			bySession[report.waiter] = row
		}
		blocker := sessionBlocker{
			sessionID: report.blocker,
			wait:      report.blocked.wait(),
		}
		if !slices.ContainsFunc(row.blockers, func(b sessionBlocker) bool { return b.sessionID == blocker.sessionID }) {
			row.blockers = append(row.blockers, blocker)
		}
	}
	for _, report := range tasks {
		id := report.blocker
		if id <= 0 || bySession[id] != nil {
			continue
		}
		row := report.blocking.row(id, databases)
		if report.blocking.LockMode != "" {
			// It waits too, but not long enough for a report that would name its blocker.
			row.wait = report.blocking.wait()
			row.blockers = []sessionBlocker{{
				sessionID: unknownBlocker,
				wait:      row.wait,
			}}
		}
		bySession[id] = row
	}

	rows := slices.SortedFunc(maps.Values(bySession), func(a, b *sessionRow) int {
		return cmp.Compare(a.sessionID, b.sessionID)
	})
	tree, err := linkBlockingTree(ctx, rows)
	if err != nil {
		return ReportSample{}, err
	}
	sampled, heads := newSampledSessions(rows, tree)
	sample := ReportSample{
		Sample: sessionhistory.Sample{
			Source:          sessionhistory.SourceReport,
			Sessions:        len(sampled),
			Heads:           heads,
			BlockedSessions: countBlockedSessions(rows),
		},
	}
	for _, s := range sampled[:min(len(sampled), maxSampleSessions)] {
		sample.Sessions = append(sample.Sessions, s.session())
	}
	return sample, nil
}

// row has what a report tells about a process. Its times have no time zone, so they are left out.
func (p *reportedProcess) row(id int, databases map[int]string) *sessionRow {
	level := 0
	if _, number, ok := strings.Cut(p.IsolationLevel, "("); ok {
		level, _ = strconv.Atoi(strings.TrimSuffix(number, ")"))
	}
	return &sessionRow{
		sessionID:        id,
		sessionOnly:      true, // a report has no counters of the request
		status:           p.Status,
		isolationLevel:   level,
		openTransactions: p.Transactions,
		transactionID:    p.Transaction,
		database:         cmp.Or(p.Database, databases[p.DatabaseID]),
		text: sessionText{
			sql: strmutil.TruncateText(p.Query, maxQueryTextLength),
		},
		session: &sessionInfo{
			userProcess: true,
			status:      p.Status,
			login:       p.Login,
			host:        p.Host,
			application: p.Application,
		},
	}
}

func (p *reportedProcess) wait() sessionWait {
	return sessionWait{
		waitType: lockWaitType(p.LockMode),
		time:     milliseconds(p.WaitTimeMs),
		resource: p.WaitResource,
	}
}

var lockModeNames = strings.NewReplacer(
	"RangeI-N", "RIn_NL",
	"RangeI-", "RIn_",
	"RangeS-", "RS_",
	"RangeX-", "RX_",
	"Sch-", "SCH_",
)

// lockWaitType returns the wait type of a lock mode as reports write it, such as LCK_M_RS_S for RangeS-S.
func lockWaitType(mode string) string {
	if mode == "" {
		return ""
	}
	return "LCK_M_" + lockModeNames.Replace(mode)
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
