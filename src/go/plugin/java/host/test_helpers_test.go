// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

// checkout is the application that runs on every fake host.
var checkout = applicationOf(fakehost.JAR)

// exportTime is when the export in the test data was recorded.
var exportTime = time.Unix(1791540100, 0)

// applicationOf names the application of a fake JVM.
func applicationOf(jar string) jvm.Application {
	return fakeproc.JVM(fakeproc.PID, fakehost.Account, jar).Application
}

// discoveryRecorder stands in for the discovery.
type discoveryRecorder struct{ lists [][]jvm.Process }

func (r *discoveryRecorder) Listed(processes []jvm.Process) { r.lists = append(r.lists, processes) }

func (r *discoveryRecorder) WhyNoJob(app, holder jvm.Application) string {
	return fmt.Sprintf("no job for %s, held by %q", app.JobName(), holder.Name)
}

func newHost(t *testing.T) (*fakehost.Host, *Host) {
	t.Helper()
	f := fakehost.New(t)
	return f, New(System{
		ProcDir:       f.Proc.Dir,
		MarkerDir:     f.Markers,
		Now:           time.Now,
		Interval:      time.Minute,
		Listen:        f.Listen,
		NewPeerLookup: f.NewPeerLookup,
		Attach:        f.Attach,
		Check:         f.Check,
	}, new(discoveryRecorder))
}

// enroll registers a job without a receiver, so that a test takes every step.
func enroll(h *Host, app jvm.Application, load Load) *Registration {
	reg := newRegistration(h, app, load)
	h.registrations[app] = reg
	return reg
}

// register ends the registration with the test, unless the test withdraws it.
func register(t *testing.T, h *Host, app jvm.Application, load Load) (reg *Registration, withdraw func()) {
	t.Helper()
	reg, err := h.Register(app, load)
	require.NoError(t, err)
	withdraw = sync.OnceFunc(reg.Withdraw)
	t.Cleanup(withdraw)
	return reg, withdraw
}

// start runs the service until the test ends or calls stop.
func start(t *testing.T, h *Host) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.Run(ctx) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	return stop
}

// applications returns the rows that the Function shows.
func applications(t *testing.T, h *Host) []javafunc.Application {
	t.Helper()
	rows, err := h.Applications()
	require.NoError(t, err)
	return rows
}

// waitForStatus waits until the Function shows one application with this status.
func waitForStatus(t *testing.T, h *Host, status string) javafunc.Application {
	t.Helper()
	return waitForStatuses(t, h, status)[0]
}

// waitForStatuses waits until the Function shows these states in the order of the
// process IDs.
func waitForStatuses(t *testing.T, h *Host, want ...string) []javafunc.Application {
	t.Helper()
	var rows []javafunc.Application
	require.Eventually(t, func() bool {
		var err error
		rows, err = h.Applications()
		return err == nil && slices.Equal(statuses(rows), want)
	}, 5*time.Second, 5*time.Millisecond, "waiting for %q", want)
	return rows
}

func readExport(t *testing.T) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	return fakehost.ReadExport(t, "../internal/ingest/testdata/java-2.34.0.json")
}

// sendExport delivers an export over a connection of the given account.
func sendExport(
	t *testing.T,
	h *Host,
	account uint32,
	process string,
	body []byte,
) *httptest.ResponseRecorder {
	t.Helper()
	return serveExport(t, h, account, fakehost.NewExportRequest(t, "127.0.0.1:338", process, body))
}

func serveExport(t *testing.T, h *Host, account uint32, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{
		account: account,
	})))
	return w
}

func statuses(rows []javafunc.Application) []string {
	var out []string
	for _, row := range rows {
		out = append(out, row.Status)
	}
	return out
}

func canceled(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	return ctx
}

// logRecorder keeps what the host part logs.
type logRecorder struct {
	mu   sync.Mutex
	text strings.Builder
}

func recordLog(h *Host) *logRecorder {
	r := new(logRecorder)
	h.log = logger.NewWithWriter(r)
	return r
}

func (r *logRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.text.Write(p)
}

func (r *logRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.text.String()
}

func (r *logRecorder) count(message string) int { return strings.Count(r.String(), message) }
