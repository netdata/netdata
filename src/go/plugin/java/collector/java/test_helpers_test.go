// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
	"github.com/netdata/netdata/go/plugins/plugin/java/jvmsd"
)

const (
	testApplication = fakehost.Application
	testInstance    = fakehost.Instance

	// waitLimit only ends a test that fails. A discovered job takes four seconds, and
	// a busy runner needs several times that.
	waitLimit = 30 * time.Second
)

// The variable belongs to the plugin, and tests that run at the same time cannot
// change it.
func TestMain(m *testing.M) {
	_ = os.Unsetenv("NETDATA_DYNCFG_RESTORE")
	os.Exit(m.Run())
}

// newConfig names the application of a fake JVM and its job.
func newConfig(jar string, load host.Load) Config {
	app := fakeproc.JVM(fakeproc.PID, fakehost.Account, jar).Application
	return Config{
		Name:        app.JobName(),
		Application: app.Name,
		Service:     app.Service,
		Account:     app.Account,
		Load:        confopt.Enum[host.LoadSpec](load),
	}
}

// newTestCollector returns the job of the application that runs on every fake host.
func newTestCollector(h *host.Host, load host.Load) *Collector {
	c := New(h)
	c.Config = newConfig(fakehost.JAR, load)
	c.isTerminal = func() bool { return false }
	return c
}

// newTestSystem connects the host part to the stand-ins.
func newTestSystem(f *fakehost.Host) host.System {
	return host.System{
		ProcDir:       f.Proc.Dir,
		MarkerDir:     f.Markers,
		Now:           time.Now,
		Interval:      time.Minute,
		LookInterval:  20 * time.Millisecond,
		ListPause:     time.Millisecond,
		Listen:        f.Listen,
		NewPeerLookup: f.NewPeerLookup,
		Attach:        f.Attach,
		Check:         f.Check,
	}
}

// newTestHost returns a host part without a running discovery.
func newTestHost(sys host.System) *host.Host { return host.New(sys, jvmsd.NewApplications(sys.Now)) }

func readExport(t *testing.T) *collectorv1.ExportMetricsServiceRequest {
	t.Helper()
	return fakehost.ReadExport(t, "../../internal/ingest/testdata/java-2.34.0.json")
}

// failingContext makes one list of the host part panic.
type failingContext struct {
	context.Context
	broken atomic.Bool
}

func (c *failingContext) Err() error {
	if c.broken.CompareAndSwap(true, false) {
		panic("broken list")
	}
	return c.Context.Err()
}

// waitForStatus waits until the Function shows the only JVM of an application with
// this status.
func waitForStatus(t *testing.T, h *host.Host, application, status string) {
	t.Helper()
	var rows []javafunc.Application
	require.Eventually(t, func() bool {
		var err error
		rows, err = h.Applications()
		return err == nil && slices.ContainsFunc(rows, func(row javafunc.Application) bool {
			return row.Name == application && row.Status == status
		})
	}, waitLimit, 5*time.Millisecond, "waiting for %s: %s", application, status)
}
