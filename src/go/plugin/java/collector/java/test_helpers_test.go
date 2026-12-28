// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"

	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
	"github.com/stretchr/testify/require"
)

const (
	testApplication = fakehost.Application
	testInstance    = fakehost.Instance
)

// newTestSystem connects the host part to the stand-ins.
func newTestSystem(f *fakehost.Host) host.System {
	return host.System{
		ProcDir:       f.Proc.Dir,
		MarkerDir:     f.Markers,
		Now:           time.Now,
		Interval:      time.Minute,
		Listen:        f.Listen,
		NewPeerLookup: f.NewPeerLookup,
		Attach:        f.Attach,
	}
}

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

// waitForStatus waits until the Function shows one application with this status.
func waitForStatus(t *testing.T, h *host.Host, status string) javafunc.Application {
	t.Helper()
	var rows []javafunc.Application
	require.Eventually(t, func() bool {
		var err error
		rows, err = h.Applications()
		return err == nil && len(rows) == 1 && rows[0].Status == status
	}, 5*time.Second, 5*time.Millisecond, "waiting for %q", status)
	return rows[0]
}
