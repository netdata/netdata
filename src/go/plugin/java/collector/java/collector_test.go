// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
)

func TestExportThroughReceiverAndCharts(t *testing.T) {
	f := fakehost.New(t)
	sys := newTestSystem(f)
	var now atomic.Pointer[time.Time]
	at := time.Unix(1791540100, 0)
	now.Store(&at)
	advance := func(d time.Duration) time.Time {
		next := now.Load().Add(d)
		now.Store(&next)
		return next
	}
	sys.Now = func() time.Time { return *now.Load() }
	h := newTestHost(sys)
	go h.Run(t.Context())
	c := newTestCollector(h, host.LoadRuntime)
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- c.Run(ctx, func() { close(ready) }) }()
	<-ready
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	waitForStatus(t, h, testApplication, "Waiting for data")

	export := readExport(t)
	client := http.Client{
		Timeout: 3 * time.Second,
	}
	defer client.CloseIdleConnections()
	send := func() {
		t.Helper()
		reply, err := client.Do(
			fakehost.NewExportRequest(t, f.Address(), testInstance, fakehost.EncodeExport(t, export)),
		)
		require.NoError(t, err)
		defer reply.Body.Close()
		require.Equal(t, http.StatusOK, reply.StatusCode)
		body, err := io.ReadAll(reply.Body)
		require.NoError(t, err)
		var response collectorv1.ExportMetricsServiceResponse
		require.NoError(t, proto.Unmarshal(body, &response))
		require.Nil(t, response.PartialSuccess)
	}
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(chartTemplateYAML), 1))
	collect := func() map[string]bool {
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		require.NoError(t, cycle.CommitCycleSuccess())
		plan, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		defer func() { require.NoError(t, plan.Commit()) }()
		created := make(map[string]bool)
		for _, a := range plan.Plan().Actions {
			if action, ok := a.(chartengine.CreateChartAction); ok {
				require.Equal(t, testApplication, action.Labels["application"])
				if action.Meta.Context != "java.application_jvms" {
					require.Equal(t, testInstance, action.Labels["instance"])
				}
				created[action.Meta.Context] = true
			}
		}
		return created
	}
	send()
	waitForStatus(t, h, testApplication, "Collecting")
	require.Len(t, collect(), 4, "JVMs and pool gauges are available before the first HTTP interval")
	fakehost.StampExport(export, advance(time.Second))
	for _, s := range export.ResourceMetrics[0].ScopeMetrics {
		for _, m := range s.Metrics {
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.Count++
				p.BucketCounts[0]++
				*p.Sum += 0.003
			}
		}
	}
	send()
	require.Len(t, collect(), 4)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	advance(6 * time.Second)
	waitForStatus(t, h, testApplication, "No fresh data")
}
