// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	commonv1 "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
)

func TestIntervalCharts(t *testing.T) {
	c := New(nil)
	ingress := ingest.New()
	ingress.Admit(testInstance, testApplication)
	export := readExport(t)
	now := time.Unix(1791540100, 0)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	poolID := "8e241975-d701-44b5-b3fd-51bba1efa402"
	contexts := map[string]string{}
	gaps := map[string]int{}
	var bucketNames []string
	tick := func() map[string]map[string]int64 {
		t.Helper()
		clear(gaps)
		cycle.BeginCycle()
		c.metrics.writeCycle(ingress.Collect(now, host.SourceMaxAge))
		require.NoError(t, cycle.CommitCycleSuccess())
		plan, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		updates := map[string]map[string]int64{}
		for _, action := range plan.Plan().Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				expected := map[string]string{"instance": testInstance, "application": testApplication}
				if strings.HasPrefix(a.Meta.Context, "java.pool_") {
					expected["pool_id"] = poolID
				}
				if a.Meta.Context == "java.pool_connections" {
					// Active and idle are sampled separately and cannot be summed reliably.
					assert.Equal(t, chartengine.ChartTypeLine, a.Meta.Type)
				}
				assert.Equal(t, expected, a.Labels)
				contexts[a.ChartID] = a.Meta.Context
			case chartengine.CreateDimensionAction:
				assert.Equal(t, "absolute", string(a.Algorithm), a.Name)
				if contexts[a.ChartID] == "java.http_request_duration" {
					bucketNames = append(bucketNames, a.Name)
				}
			case chartengine.UpdateChartAction:
				dst := map[string]int64{}
				for _, d := range a.Values {
					if d.IsEmpty {
						gaps[contexts[a.ChartID]]++
					} else {
						dst[d.Name] = d.Int64
					}
				}
				if len(dst) > 0 {
					updates[contexts[a.ChartID]] = dst
				}
			case chartengine.RemoveChartAction:
				delete(contexts, a.ChartID)
			}
		}
		require.NoError(t, plan.Commit())
		return updates
	}
	revoke := func() {
		ingress.Remove(testInstance)
		c.metrics.forget([]string{testInstance})
	}
	send := func() {
		t.Helper()
		fakehost.StampExport(export, now)
		_, err := ingress.Ingest(testInstance, export, now)
		require.NoError(t, err)
	}

	send()
	expected := map[string]map[string]int64{
		"java.pool_connections":      {"active": 3, "idle": 7},
		"java.pool_pending_requests": {"waiting": 0},
		"java.pool_connection_limit": {"limit": 10},
	}
	assert.Equal(t, expected, tick())
	h := export.ResourceMetrics[0].ScopeMetrics[0].Metrics[0].GetHistogram()
	p := h.DataPoints[0]
	p.Count++
	p.BucketCounts[2]++
	*p.Sum += .02
	now = now.Add(time.Second)
	send()
	expected["java.http_requests"] = map[string]int64{"requests": 1}
	expected["java.http_server_errors"] = map[string]int64{"5xx": 1}
	expected["java.http_unclassified_responses"] = map[string]int64{"unclassified": 0}
	expected["java.http_request_duration"] = map[string]int64{
		"0.005": 0, "0.01": 0, "0.025": 1, "0.05": 0, "0.075": 0, "0.1": 0, "0.25": 0,
		"0.5": 0, "0.75": 0, "1": 0, "2.5": 0, "5": 0, "7.5": 0, "10": 0, "+Inf": 0,
	}
	assert.Equal(t, expected, tick())
	require.Len(t, contexts, 7)
	assert.Equal(
		t,
		[]string{
			"0.005",
			"0.01",
			"0.025",
			"0.05",
			"0.075",
			"0.1",
			"0.25",
			"0.5",
			"0.75",
			"1",
			"2.5",
			"5",
			"7.5",
			"10",
			"+Inf",
		},
		bucketNames,
	)

	missing := proto.CloneOf(p)
	missing.Attributes = nil
	missing.StartTimeUnixNano = uint64(now.Add(time.Millisecond).UnixNano())
	h.DataPoints = append(h.DataPoints, missing)
	now = now.Add(time.Second)
	send()
	updates := tick()
	assert.NotContains(t, updates, "java.http_server_errors", "an unknown classification is not a measured zero")
	assert.Equal(t, 1, gaps["java.http_server_errors"], "the Agent must receive an explicit gap")
	assert.Equal(t, map[string]int64{"unclassified": 8}, updates["java.http_unclassified_responses"])
	now = now.Add(time.Second)
	send()
	updates = tick()
	assert.Equal(t, map[string]int64{"5xx": 0}, updates["java.http_server_errors"], "measured idle")
	assert.Equal(t, map[string]int64{"requests": 0}, updates["java.http_requests"])

	// Silence alone lets the Agent interpolate the missing second on recovery.
	now = now.Add(time.Second)
	assert.Empty(t, tick())
	assert.Equal(t, map[string]int{
		"java.http_requests": 1, "java.http_unclassified_responses": 1, "java.http_server_errors": 1, "java.http_request_duration": 15,
		"java.pool_connections": 2, "java.pool_pending_requests": 1, "java.pool_connection_limit": 1,
	}, gaps)
	now = now.Add(time.Second)
	assert.Empty(t, tick())
	assert.Len(t, gaps, 7)
	for range 10 {
		now = now.Add(time.Second)
		assert.Empty(t, tick())
		assert.Len(t, gaps, 7, "interpolation is possible even after a long outage")
	}
	revoke()
	for range 12 {
		now = now.Add(time.Second)
		assert.Empty(t, tick())
	}
	assert.Empty(t, contexts)
	count := 0
	c.store.Read(metrix.ReadRaw()).ForEachSeries(func(_ string, _ metrix.LabelView, _ metrix.SampleValue) { count++ })
	assert.Zero(t, count, "retired series leave the store")

	// On reconnection there is an observed pool snapshot but no HTTP rate.
	ingress.Admit(testInstance, testApplication)
	send()
	assert.Len(t, tick(), 3)
	// With valid HTTP-only exports the last closed pool must retire, even
	// when the application continues serving requests.
	resource := export.ResourceMetrics[0]
	all := resource.ScopeMetrics
	resource.ScopeMetrics = all[:1]
	for range 14 {
		now = now.Add(time.Second)
		send()
		tick()
	}
	require.Len(t, contexts, 4)
	resource.ScopeMetrics = all
	// A different pool has no previous history to protect. Its very first
	// observation may be the only time contention is sampled.
	poolID = "8e241975-d701-44b5-b3fd-51bba1efa403"
	for _, metric := range all[1].Metrics {
		for _, point := range metric.GetGauge().DataPoints {
			for _, attr := range point.Attributes {
				if attr.Key == "pool.id" {
					attr.Value.Value = &commonv1.AnyValue_StringValue{
						StringValue: poolID,
					}
				}
			}
		}
	}
	now = now.Add(time.Second)
	send()
	assert.Equal(t, expected["java.pool_connections"], tick()["java.pool_connections"])
	revoke()
	// Simulate re-admission to the same charts after a policy exclusion.
	ingress.Restore(testInstance, testApplication)
	now = now.Add(8 * time.Second)
	send()
	assert.Empty(t, tick())
	assert.Len(t, gaps, 7)
	now = now.Add(time.Second)
	p.Count++
	p.BucketCounts[2]++
	*p.Sum += .02
	send()
	assert.Equal(t, expected, tick())
}

func TestJVMChart(t *testing.T) {
	c := New(nil)
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	// A nil value is a gap.
	tick := func(jvms *host.JVMs) map[string]any {
		t.Helper()
		cycle.BeginCycle()
		c.metrics.writeJVMs(testApplication, jvms)
		require.NoError(t, cycle.CommitCycleSuccess())
		plan, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		defer func() { require.NoError(t, plan.Commit()) }()
		values := make(map[string]any)
		for _, action := range plan.Plan().Actions {
			if update, ok := action.(chartengine.UpdateChartAction); ok {
				for _, v := range update.Values {
					values[v.Name] = v.Int64
					if v.IsEmpty {
						values[v.Name] = nil
					}
				}
			}
		}
		return values
	}
	counts := map[string]any{
		"collecting": int64(1),
		"no data":    int64(2),
		"waiting":    int64(3),
		"refused":    int64(4),
		"not loaded": int64(5),
	}
	assert.Equal(t, counts, tick(&host.JVMs{
		Collecting: 1,
		NoData:     2,
		Waiting:    3,
		Refused:    4,
		NotLoaded:  5,
	}))
	for state := range counts {
		counts[state] = nil
	}
	assert.Equal(t, counts, tick(nil), "unknown JVMs are a gap")
	for state := range counts {
		counts[state] = int64(0)
	}
	assert.Equal(t, counts, tick(&host.JVMs{}), "no JVM is a measured zero")
}

func TestIndependentProducerCharts(t *testing.T) {
	c := New(nil)
	ingress := ingest.New()
	export := readExport(t)
	now := time.Unix(1791540100, 0)
	for _, instance := range []string{"broken", "healthy", "replacement"} {
		ingress.Admit(instance, testApplication)
		payload := proto.CloneOf(export)
		resource := payload.ResourceMetrics[0]
		resource.ScopeMetrics = resource.ScopeMetrics[:1]
		h := resource.ScopeMetrics[0].Metrics[0].GetHistogram()
		if instance == "broken" {
			h.DataPoints[0].ExplicitBounds[0] = 0.001
		}
		for i := range 2 {
			if instance == "replacement" && i == 0 {
				continue
			}
			at := now.Add(time.Duration(i) * time.Second)
			fakehost.StampExport(payload, at)
			_, err := ingress.Ingest(instance, payload, at)
			if instance == "broken" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		}
	}
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	apps := ingress.Collect(now.Add(time.Second), host.SourceMaxAge)
	require.Len(t, apps, 1)
	assert.Equal(t, "healthy", apps[0].Instance)
	c.metrics.writeCycle(apps)
	require.NoError(t, cycle.CommitCycleSuccess())
	_, ok = c.store.Read(metrix.ReadFlatten()).
		Value("http_requests", metrix.Labels{
			"measure_field": "requests",
			"instance":      "healthy",
			"application":   testApplication,
		})
	assert.True(t, ok)
}
