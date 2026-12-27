// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const (
	testBootID         = "11111111-1111-1111-1111-111111111111"
	fixtureInstance    = "fixture-instance"
	fixtureApplication = "fixture-service"
)

type fixtureHelper struct {
	address   string
	mu        sync.Mutex
	processes []protocol.Process
	requests  []protocol.AttachRequest
	outcome   string
}

// Keep the journal and helper protocol on the real port. Map it to a private
// loopback socket for this test and reuse the same address across restarts.
func (h *fixtureHelper) listen(network, address string) (net.Listener, error) {
	if network != "tcp4" || address != fmt.Sprintf("127.0.0.1:%d", protocol.ReceiverPort) {
		return nil, fmt.Errorf("unexpected receiver address %s %s", network, address)
	}
	if h.address == "" {
		h.address = "127.0.0.1:0"
	}
	listener, err := net.Listen(network, h.address)
	if err == nil {
		h.address = listener.Addr().String()
	}
	return listener, err
}

func (h *fixtureHelper) discover(context.Context) ([]protocol.Process, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]protocol.Process(nil), h.processes...), nil
}

func (h *fixtureHelper) attach(_ context.Context, req protocol.AttachRequest) protocol.AttachResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, req)
	return protocol.AttachResult{
		Status: h.outcome,
		Detail: "fixture outcome",
	}
}

func (h *fixtureHelper) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.requests)
}

func runtimeFixture(t *testing.T) (RuntimeConfig, *fixtureHelper) {
	t.Helper()
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "sys/kernel/random"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(proc, "sys/kernel/random/boot_id"), []byte(testBootID+"\n"), 0600))
	runtime := RuntimeConfig{
		StateDir: filepath.Join(root, "state"),
		ProcDir:  proc,
	}
	helper := &fixtureHelper{
		processes: []protocol.Process{{
			PID:         42,
			StartTime:   9876,
			BootID:      testBootID,
			UID:         10001,
			GID:         10001,
			Application: "checkout",
			Location:    "Host",
			Eligible:    true,
		}},
		outcome: protocol.Attached,
	}
	return runtime, helper
}

func fixtureCollector(runtime RuntimeConfig, helper *fixtureHelper) *Collector {
	c := New(runtime)
	c.helper = helper
	c.listen = helper.listen
	c.LiveInstrumentation = true
	c.isTerminal = func() bool { return false }
	return c
}

func startFixture(t *testing.T, runtime RuntimeConfig, helper *fixtureHelper, include ...string) (*Collector, func()) {
	t.Helper()
	c := fixtureCollector(runtime, helper)
	if len(include) > 0 {
		c.Include = strings.Join(include, " ")
	}
	require.NoError(t, c.Init(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() { done <- c.Run(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("run not ready")
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("run did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return c, stop
}

// applications returns the rows that the Function shows.
func applications(c *Collector) []javafunc.Application {
	return functionDeps{
		collector: c,
	}.Applications()
}

// waitForRow waits until the Function shows one application that satisfies match.
func waitForRow(t *testing.T, c *Collector, match func(javafunc.Application) bool) {
	t.Helper()
	require.Eventually(t, func() bool {
		rows := applications(c)
		return len(rows) == 1 && match(rows[0])
	}, 5*time.Second, 10*time.Millisecond)
}

func waitForStatus(t *testing.T, c *Collector, status string) {
	t.Helper()
	waitForRow(t, c, func(row javafunc.Application) bool { return row.Status == status })
}

func openTestJournal(t *testing.T, runtime RuntimeConfig) *journal {
	t.Helper()
	j, err := openJournal(runtime.StateDir, testBootID)
	require.NoError(t, err)
	t.Cleanup(j.close)
	return j
}

// completeAttempt dispatches the first pending application and acknowledges the result.
func completeAttempt(
	t *testing.T,
	c *Collector,
	j *journal,
	pending []protocol.Process,
	result protocol.AttachResult,
) *protocol.AttachRequest {
	t.Helper()
	req, err := c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req)
	require.NoError(t, c.acknowledge(j, req.Instance(), result))
	return req
}

func readState(t *testing.T, runtime RuntimeConfig) persistentState {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(runtime.StateDir, "state.json"))
	require.NoError(t, err)
	var s persistentState
	require.NoError(t, json.Unmarshal(b, &s))
	return s
}

func writeProcessStat(t *testing.T, runtime RuntimeConfig, p protocol.Process, state string) {
	t.Helper()
	pid := strconv.Itoa(p.PID)
	dir := filepath.Join(runtime.ProcDir, pid)
	require.NoError(t, os.MkdirAll(dir, 0700))
	stat := pid + " (java) " + state + " " + strings.Repeat("0 ", 18) + strconv.FormatUint(p.StartTime, 10)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(stat), 0600))
}

// readExport returns the recorded agent export with the identity of the given application.
func readExport(t *testing.T, instance, application string) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	data, err := os.ReadFile("internal/ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	data = bytes.ReplaceAll(data, []byte(fixtureInstance), []byte(instance))
	data = bytes.ReplaceAll(data, []byte(fixtureApplication), []byte(application))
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

// newExportRequest builds the request of an attached JVM.
func newExportRequest(t *testing.T, token string, body []byte) *http.Request {
	t.Helper()
	url := "https://127.0.0.1:" + strconv.Itoa(int(protocol.ReceiverPort)) + "/v1/metrics"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("x-netdata-java-token", token)
	return req
}

func sendExport(t *testing.T, c *Collector, token string, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	c.handleExport(w, newExportRequest(t, token, body))
	return w
}
