// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataRespSystemAsyncMetrics, _ = os.ReadFile("testdata/resp_system_async_metrics.csv")
	dataRespSystemMetrics, _      = os.ReadFile("testdata/resp_system_metrics.csv")
	dataRespSystemEvents, _       = os.ReadFile("testdata/resp_system_events.csv")
	dataRespSystemParts, _        = os.ReadFile("testdata/resp_system_parts.csv")
	dataRespSystemDisks, _        = os.ReadFile("testdata/resp_system_disks.csv")
	dataRespLongestQueryTime, _   = os.ReadFile("testdata/resp_longest_query_time.csv")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":             dataConfigJSON,
		"dataConfigYAML":             dataConfigYAML,
		"dataRespSystemAsyncMetrics": dataRespSystemAsyncMetrics,
		"dataRespSystemMetrics":      dataRespSystemMetrics,
		"dataRespSystemEvents":       dataRespSystemEvents,
		"dataRespSystemParts":        dataRespSystemParts,
		"dataRespSystemDisks":        dataRespSystemDisks,
		"dataRespLongestQueryTime":   dataRespLongestQueryTime,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		wantFail bool
		config   Config
	}{
		"success with default":  {config: New().Config},
		"fail when URL not set": {wantFail: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config
			t.Cleanup(func() { collr.Cleanup(context.Background()) })

			if test.wantFail {
				assert.Error(t, collr.Init(t.Context()))
			} else {
				assert.NoError(t, collr.Init(t.Context()))
			}
		})
	}
}

func fixture(query string) []byte {
	switch query {
	case querySystemEvents:
		return dataRespSystemEvents
	case querySystemMetrics:
		return dataRespSystemMetrics
	case querySystemAsyncMetrics:
		return dataRespSystemAsyncMetrics
	case querySystemParts:
		return dataRespSystemParts
	case querySystemDisks:
		return dataRespSystemDisks
	case queryLongestQueryTime:
		return dataRespLongestQueryTime
	}
	return nil
}

func newTestCollector(t *testing.T, response func(string) []byte) *Collector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := response(r.URL.Query().Get("query"))
		if body == nil {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	creator, ok := collectorapi.DefaultRegistry.Lookup("clickhouse")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	c := creator.CreateV2().(*Collector)
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collectCycle(t *testing.T, ctx context.Context, c *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := managed.CycleController()
	cc.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cc.AbortCycle()
		return err
	}
	return cc.CommitCycleSuccess()
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, fixture)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read(metrix.ReadRaw()).CollectMeta().LastSuccessSeq)
	require.NoError(t, collectCycle(t, t.Context(), c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	r := c.MetricStore().Read()
	for name, tc := range map[string]struct {
		metric string
		labels metrix.Labels
		want   float64
	}{
		"cumulative opens":   {metric: "events_FileOpen", want: 1568962},
		"memory":             {metric: "metrics_MemoryTracking", want: 1270999152},
		"uptime":             {metric: "async_metrics_Uptime", want: 64380},
		"query milliseconds": {metric: "LongestRunningQueryTime", want: 73},
		"bytes used":         {metric: "disk_used_space_bytes", labels: metrix.Labels{"disk_name": "default"}, want: 45184565248},
		"table bytes":        {metric: "table_size_bytes", labels: metrix.Labels{"table": "metric_log", "database": "system"}, want: 18302533},
		"table parts":        {metric: "table_parts", labels: metrix.Labels{"table": "query_log", "database": "system"}, want: 5},
		"table rows":         {metric: "table_rows", labels: metrix.Labels{"table": "trace_log", "database": "system"}, want: 1733076},
	} {
		t.Run(name, func(t *testing.T) {
			v, ok := r.Value(tc.metric, tc.labels)
			require.True(t, ok)
			assert.Equal(t, tc.want, v)
		})
	}
}

func TestCollector_QueryEvents(t *testing.T) {
	var restart atomic.Bool
	c := newTestCollector(t, func(q string) []byte {
		switch q {
		case querySystemEvents:
			if restart.Load() {
				return []byte("event,value\nQuery,1\n")
			}
			return []byte("event,value\nQuery,120\nSelectQuery,100\nInsertQuery,20\nFailedQuery,9\nFailedSelectQuery,7\nFailedInsertQuery,2\n")
		case querySystemAsyncMetrics:
			return []byte("metric,value\nReplicasMaxAbsoluteDelay,3.4567\n")
		}
		return fixture(q)
	})
	require.NoError(t, collectCycle(t, t.Context(), c))
	r := c.MetricStore().Read()
	for name, want := range map[string]float64{
		"events_SuccessfulQuery":                 111,
		"events_SuccessfulSelectQuery":           93,
		"events_SuccessfulInsertQuery":           18,
		"async_metrics_ReplicasMaxAbsoluteDelay": 3456,
	} {
		got, ok := r.Value(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, want, got, name)
	}
	restart.Store(true)
	require.NoError(t, collectCycle(t, t.Context(), c))
	r = c.MetricStore().Read()
	for name, want := range map[string]float64{
		"events_SuccessfulQuery":       1,
		"events_FailedQuery":           0,
		"events_SuccessfulSelectQuery": 0,
		"events_SuccessfulInsertQuery": 0,
	} {
		got, ok := r.Value(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, want, got, name)
	}
}

func TestCollector_Errors(t *testing.T) {
	for name, tc := range map[string]struct{ query, body string }{
		"unexpected response":        {querySystemEvents, "hello and\n goodbye"},
		"wrong disk columns":         {querySystemDisks, "name,total_space,free_space\ndisk,30,10\n"},
		"unknown events":             {querySystemEvents, "event,value\nUnknown,5\n"},
		"empty metrics":              {querySystemMetrics, "metric,value\n"},
		"empty asynchronous metrics": {querySystemAsyncMetrics, "metric,value\n"},
		"incomplete parts":           {querySystemParts, "database,table,bytes,parts,rows\ndb,t,12,1\n"},
		"denied disks":               {querySystemDisks, ""},
		"denied processes":           {queryLongestQueryTime, ""},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(q string) []byte {
				if q != tc.query {
					return fixture(q)
				}
				if tc.body == "" {
					return nil
				}
				return []byte(tc.body)
			})
			require.Error(t, c.Check(t.Context()))
			require.Error(t, collectCycle(t, t.Context(), c))
			_, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("events_FileOpen", nil)
			assert.False(t, ok, "an aborted poll must not publish earlier writes")
		})
	}
}

func TestCollector_Unreachable(t *testing.T) {
	srv := httptest.NewServer(nil)
	srv.Close()
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.Error(t, c.Check(t.Context()))
	require.Error(t, collectCycle(t, t.Context(), c))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, collectCycle(t, ctx, c), context.Canceled)
}

// A failed poll can discover a new table before the last request fails.
// Its bound gauges must still publish when the next poll commits.
func TestCollector_TableRecovery(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	c := newTestCollector(t, func(q string) []byte {
		switch q {
		case querySystemParts:
			if fail.Load() {
				return []byte("database,table,bytes,parts,rows\ndb,t,11,1,7\n")
			}
			return []byte("database,table,bytes,parts,rows\ndb,t,33,1,21\n")
		case queryLongestQueryTime:
			if fail.Load() {
				return nil
			}
		}
		return fixture(q)
	})
	require.Error(t, collectCycle(t, t.Context(), c))
	labels := metrix.Labels{"database": "db", "table": "t"}
	_, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("table_rows", labels)
	require.False(t, ok)
	fail.Store(false)
	require.NoError(t, collectCycle(t, t.Context(), c))
	v, ok := c.MetricStore().Read().Value("table_rows", labels)
	require.True(t, ok)
	assert.Equal(t, float64(21), v)
}

func TestCollector_InventoryLifecycle(t *testing.T) {
	const (
		present = iota
		failed
		missing
	)
	var phase atomic.Int32
	c := newTestCollector(t, func(q string) []byte {
		if phase.Load() != present {
			switch q {
			case querySystemParts:
				return []byte("database,table,bytes,parts,rows\n")
			case querySystemDisks:
				return []byte("name,free_space,total_space\n")
			case querySystemAsyncMetrics:
				return []byte("metric,value\nUptime,10\n")
			case queryLongestQueryTime:
				if phase.Load() == failed {
					return nil
				}
			}
		}
		return fixture(q)
	})
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	poll := func() chartengine.Plan {
		t.Helper()
		require.NoError(t, collectCycle(t, t.Context(), c))
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
	inventory := func(plan chartengine.Plan) map[string]map[string]string {
		charts := make(map[string]map[string]string)
		for _, action := range plan.Actions {
			if ch, ok := action.(chartengine.CreateChartAction); ok && len(ch.Labels) > 0 {
				charts[ch.ChartID] = ch.Labels
			}
		}
		return charts
	}
	initial := inventory(poll())
	require.NotEmpty(t, initial)
	phase.Store(failed)
	require.Error(t, collectCycle(t, t.Context(), c))
	uptime, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("async_metrics_Uptime", nil)
	require.True(t, ok)
	assert.Equal(t, float64(64380), uptime)
	phase.Store(missing)
	var removed []string
	for _, action := range poll().Actions {
		if ch, ok := action.(chartengine.RemoveChartAction); ok {
			removed = append(removed, ch.ChartID)
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(initial)), removed)
	assert.Empty(t, c.metrics.tables, "bound gauges must leave with the inventory")
	for range 25 {
		for _, action := range poll().Actions {
			if _, removed := action.(chartengine.RemoveChartAction); removed {
				t.Fatalf("a missing server metric should leave a gap: %#v", action)
			}
		}
	}
	phase.Store(present)
	assert.Equal(t, initial, inventory(poll()))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_TableIdentity(t *testing.T) {
	// These pairs collide when concatenated directly or joined with a bare underscore.
	c := newTestCollector(t, func(q string) []byte {
		if q == querySystemParts {
			return []byte("database,table,bytes,parts,rows\nbc,a,5,1,2\nc,ab,8,1,3\nb_c,a,9,1,4\nc,a_b,11,1,5\n")
		}
		return fixture(q)
	})
	require.NoError(t, collectCycle(t, t.Context(), c))
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	defer attempt.Abort()
	type table struct{ db, name string }
	got := map[string][]table{}
	for _, action := range attempt.Plan().Actions {
		if ch, ok := action.(chartengine.CreateChartAction); ok && ch.Labels["table"] != "" {
			got[ch.Meta.Context] = append(got[ch.Meta.Context], table{ch.Labels["database"], ch.Labels["table"]})
		}
	}
	require.NotEmpty(t, got)
	for ctx, tables := range got {
		assert.ElementsMatch(t, []table{{"bc", "a"}, {"c", "ab"}, {"b_c", "a"}, {"c", "a_b"}}, tables, ctx)
	}
}
