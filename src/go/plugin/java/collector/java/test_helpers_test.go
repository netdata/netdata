// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/peercred"
	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	testAccount     = 1001
	testApplication = "checkout.jar"
	testInstance    = "8388608:12345"
)

// host stands in for a host with one eligible JVM and for the helper.
type host struct {
	t       *testing.T
	proc    fakeproc.Root
	markers string
	jvm     jvm.Process
	// account owns all connections to the receiver.
	account uint32
	outcome string

	mu       sync.Mutex
	address  string
	requests []protocol.AttachRequest
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{
		t:       t,
		proc:    fakeproc.New(t),
		markers: filepath.Join(t.TempDir(), "markers"),
		jvm:     fakeproc.JVM(fakeproc.PID, testAccount, testApplication),
		account: testAccount,
		outcome: protocol.Attached,
	}
	require.NoError(t, os.Mkdir(h.markers, 0o755))
	h.proc.Add(h.jvm)
	return h
}

// listen maps the receiver's port to one private port for this test.
func (h *host) listen(network, address string) (net.Listener, error) {
	if network != "tcp4" || address != "127.0.0.1:338" {
		return nil, fmt.Errorf("unexpected receiver address %s %s", network, address)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.address == "" {
		h.address = "127.0.0.1:0"
	}
	listener, err := net.Listen(network, h.address)
	if err == nil {
		h.address = listener.Addr().String()
	}
	return listener, err
}

func (h *host) lookup() (peercred.Lookup, error) {
	return func(*net.TCPConn) (uint32, error) { return h.account, nil }, nil
}

func (h *host) attach(_ context.Context, req protocol.AttachRequest) protocol.AttachResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, req)
	if h.outcome != protocol.Blocked {
		h.load(req.ID())
	}
	return protocol.AttachResult{
		Status: h.outcome,
		Detail: "detail of the helper",
	}
}

// load leaves what the helper and the extension leave in the JVM.
func (h *host) load(id procfs.ID) {
	h.mark(id)
	h.proc.StartAgent(id.PID)
}

func (h *host) mark(id procfs.ID) {
	h.t.Helper()
	require.NoError(h.t, marker.Create(h.markers, id))
}

// attached returns all requests to load the agent.
func (h *host) attached() []protocol.AttachRequest {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]protocol.AttachRequest(nil), h.requests...)
}

func (h *host) collector() *Collector {
	c := New()
	c.LiveInstrumentation = true
	c.attach = h.attach
	c.listen = h.listen
	c.newPeerLookup = h.lookup
	c.isTerminal = func() bool { return false }
	c.procDir = h.proc.Dir
	c.markerDir = h.markers
	return c
}

func (h *host) start(include ...string) (*Collector, func()) {
	h.t.Helper()
	c := h.collector()
	if len(include) > 0 {
		c.Include = strings.Join(include, " ")
	}
	return c, h.run(c)
}

// run returns a function that stops the job.
func (h *host) run(c *Collector) func() {
	t := h.t
	t.Helper()
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() { done <- c.Run(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("run failed: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("run not ready")
	}
	stop := sync.OnceFunc(func() {
		cancel()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("run did not stop")
		}
	})
	t.Cleanup(stop)
	return stop
}

// applications returns the rows that the Function shows.
func applications(t *testing.T, c *Collector) []javafunc.Application {
	t.Helper()
	rows, err := functionDeps{
		collector: c,
	}.Applications()
	require.NoError(t, err)
	return rows
}

// waitForStatus waits until the Function shows one application with this status.
func waitForStatus(t *testing.T, c *Collector, status string) javafunc.Application {
	t.Helper()
	var rows []javafunc.Application
	require.Eventually(t, func() bool {
		rows = applications(t, c)
		return len(rows) == 1 && rows[0].Status == status
	}, 5*time.Second, 10*time.Millisecond)
	return rows[0]
}

// readExport returns a recorded agent export.
func readExport(t *testing.T) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	data, err := os.ReadFile("internal/ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	export := new(collectorv1.ExportMetricsServiceRequest)
	require.NoError(t, protojson.Unmarshal(data, export))
	return export
}

// stampExport sets the sample time of every data point.
func stampExport(export *collectorv1.ExportMetricsServiceRequest, now time.Time) {
	for _, scope := range export.ResourceMetrics[0].ScopeMetrics {
		for _, m := range scope.Metrics {
			for _, p := range m.GetGauge().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
		}
	}
}

func encodeExport(t *testing.T, export *collectorv1.ExportMetricsServiceRequest) []byte {
	t.Helper()
	body, err := proto.Marshal(export)
	require.NoError(t, err)
	return body
}

// newExportRequest builds the request of an instrumented JVM.
func newExportRequest(t *testing.T, address, process string, body []byte) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+address+"/v1/metrics", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("x-netdata-java-process", process)
	return req
}

// sendExport delivers an export over a connection of the given account.
func sendExport(t *testing.T, c *Collector, account uint32, process string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := newExportRequest(t, "127.0.0.1:338", process, body)
	w := httptest.NewRecorder()
	c.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{account: account})))
	return w
}
