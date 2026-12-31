// SPDX-License-Identifier: GPL-3.0-or-later

// Package fakehost stands in for the kernel, the root helper and one eligible JVM
// in tests.
package fakehost

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/peercred"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	Account = 1001
	JAR     = "checkout.jar"
	// Application is the name without version, and the name of the service, too.
	Application = "checkout"
	Instance    = "8388608:12345"
)

// Host has the methods that host.System needs.
type Host struct {
	t       testing.TB
	Proc    fakeproc.Root
	Markers string
	JVM     jvm.Process
	// Account owns all connections to the receiver.
	Account uint32
	// Outcome is the answer of the helper to a load.
	Outcome string
	// CheckOutcome is its answer to a check.
	CheckOutcome string

	mu       sync.Mutex
	address  string
	listener net.Listener
	requests []protocol.Request
	checks   []protocol.Request
}

func New(t testing.TB) *Host {
	t.Helper()
	h := &Host{
		t:       t,
		Proc:    fakeproc.New(t),
		Markers: filepath.Join(t.TempDir(), "markers"),
		JVM:     fakeproc.JVM(fakeproc.PID, Account, JAR),
		Account: Account,
		Outcome: protocol.Attached,
		address: "127.0.0.1:0",

		CheckOutcome: protocol.Ready,
	}
	require.NoError(t, os.Mkdir(h.Markers, 0o755))
	h.Proc.Add(h.JVM)
	return h
}

// Listen maps the receiver's port to one private port for this test.
func (h *Host) Listen(network, address string) (net.Listener, error) {
	if network != "tcp4" || address != "127.0.0.1:338" {
		return nil, fmt.Errorf("unexpected receiver address %s %s", network, address)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	listener, err := net.Listen(network, h.address)
	if err == nil {
		h.address, h.listener = listener.Addr().String(), listener
	}
	return listener, err
}

// Address is where the receiver listens or has listened.
func (h *Host) Address() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.address
}

// FailReceiver ends the open receiver from outside.
func (h *Host) FailReceiver() {
	h.mu.Lock()
	defer h.mu.Unlock()
	require.NoError(h.t, h.listener.Close())
}

func (h *Host) NewPeerLookup() (peercred.Lookup, error) {
	return func(*net.TCPConn) (uint32, error) { return h.Account, nil }, nil
}

func (h *Host) Attach(_ context.Context, req protocol.Request) protocol.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, req)
	if procfs.Exited(h.Proc.Dir, req.ID()) {
		return protocol.Result{
			Status: protocol.Blocked,
			Detail: "the process has exited",
		}
	}
	switch h.Outcome {
	case protocol.Blocked:
	case protocol.Unknown:
		// The helper gives up before the agent runs.
		h.Mark(req.ID())
	default:
		h.Load(req.ID())
	}
	return protocol.Result{
		Status: h.Outcome,
		Detail: "detail of the helper",
	}
}

// Check changes nothing in the JVM.
func (h *Host) Check(_ context.Context, req protocol.Request) protocol.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checks = append(h.checks, req)
	return protocol.Result{
		Status: h.CheckOutcome,
		Detail: "detail of the helper",
	}
}

// Load leaves what the helper and the extension leave in the JVM.
func (h *Host) Load(id procfs.ID) {
	h.t.Helper()
	h.Mark(id)
	h.Proc.StartAgent(id.PID)
}

func (h *Host) Mark(id procfs.ID) {
	h.t.Helper()
	require.NoError(h.t, marker.Create(h.Markers, id))
}

// Attached returns all requests to load the agent.
func (h *Host) Attached() []protocol.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.requests)
}

// Checked returns all requests to check a JVM.
func (h *Host) Checked() []protocol.Request {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.checks)
}

// ReadExport returns a recorded agent export with the time of the recording.
func ReadExport(t testing.TB, path string) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	export := new(collectorv1.ExportMetricsServiceRequest)
	require.NoError(t, protojson.Unmarshal(data, export))
	return export
}

// StampExport sets the sample time of every data point.
func StampExport(export *collectorv1.ExportMetricsServiceRequest, now time.Time) {
	for _, scope := range export.ResourceMetrics[0].ScopeMetrics {
		for _, m := range scope.Metrics {
			for _, p := range m.GetGauge().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range m.GetSum().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
		}
	}
}

func EncodeExport(t testing.TB, export *collectorv1.ExportMetricsServiceRequest) []byte {
	t.Helper()
	body, err := proto.Marshal(export)
	require.NoError(t, err)
	return body
}

// NewExportRequest builds the request of an instrumented JVM.
func NewExportRequest(t testing.TB, address, process string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+address+"/v1/metrics", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("x-netdata-java-process", process)
	return req
}
