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
	// The Function offers the charts of the JVM. The one of the application has another label.
	engine := collecttest.NewChartEngine(t, c)
	collect := func() {
		t.Helper()
		created := make(map[string][]string)
		for _, chart := range createdCharts(collecttest.CollectPlan(t, c, engine)) {
			require.Equal(t, testApplication, chart.Labels["application"])
			created[chart.Labels["jvm"]] = append(created[chart.Labels["jvm"]], chart.Meta.Context)
		}
		require.Len(t, created, 2)
		require.Len(t, created[""], 1)
		rows, err := h.Applications()
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.ElementsMatch(t, created[rows[0].JVM], rows[0].Charts)
	}
	send()
	waitForStatus(t, h, testApplication, "Collecting")
	collect()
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
	require.Empty(t, createdCharts(collecttest.CollectPlan(t, c, engine)))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	advance(6 * time.Second)
	waitForStatus(t, h, testApplication, "No fresh data")
}

func createdCharts(plan chartengine.Plan) []chartengine.CreateChartAction {
	var created []chartengine.CreateChartAction
	for _, a := range plan.Actions {
		if action, ok := a.(chartengine.CreateChartAction); ok {
			created = append(created, action)
		}
	}
	return created
}

// The job refuses the data of a JVM with the agent, so a chart would never have a value.
func TestNoChartsWithoutMonitoring(t *testing.T) {
	f := fakehost.New(t)
	f.Load(f.JVM.ID)
	h := newTestHost(newTestSystem(f))
	go h.Run(t.Context())
	c := newTestCollector(h, host.LoadNever)
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	ready, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- c.Run(ctx, func() { close(ready) }) }()
	<-ready
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	waitForStatus(t, h, testApplication, "Not monitored")
	require.Empty(t, collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions)
}
