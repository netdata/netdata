// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t, New(), readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   bool
	}{
		"defaults":           {},
		"missing URL":        {configure: func(c *Collector) { c.URL = "" }, wantErr: true},
		"URL without scheme": {configure: func(c *Collector) { c.URL = "127.0.0.1:9870/jmx" }, wantErr: true},
		"invalid TLS CA":     {configure: func(c *Collector) { c.TLSCA = "testdata/missing-ca" }, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			if tc.configure != nil {
				tc.configure(c)
			}
			err := c.Init(t.Context())
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

// An Init error is not retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	assert.ErrorContains(t, c.Check(t.Context()), "bearer token file")
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		wantErr string // optional part of the error; the operator needs it to fix the job
	}{
		"unsupported process": {
			body:    string(readFile(t, "testdata/unknownnode.json")),
			wantErr: "UnknownNode",
		},
		"no JVM":          {body: `{"beans":[{"modelerType":"FSNamesystem","CapacityTotal":1}]}`},
		"no process name": {body: `{"beans":[{"modelerType":"JvmMetrics"}]}`},
		"malformed first JVM process": {body: `{"beans":[
            {"modelerType":"JvmMetrics","tag.ProcessName":5},
            {"modelerType":"JvmMetrics","tag.ProcessName":"DataNode"}
        ]}`},
		"no usable metrics": {
			body: `{"beans":[{"modelerType":"JvmMetrics","tag.ProcessName":"DataNode","GcCount":"bad"}]}`,
		},
		"empty":        {body: `{"beans":[]}`},
		"invalid JSON": {body: "error"},
		"HTTP error":   {body: ""},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, tc.body)
			err := c.Check(t.Context())
			require.Error(t, err)
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			}
			_, err = collecttest.CollectScalarSeries(c)
			require.Error(t, err)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		fixture string
		want    map[string]float64
	}{
		"DataNode": {
			fixture: "testdata/datanode.json",
			want: map[string]float64{
				"dna_bytes_read":                     80689178,
				"dna_bytes_written":                  500960407,
				"fsds_capacity_remaining":            32920760320,
				"fsds_capacity_total":                53675536384,
				"fsds_capacity_used":                 20754776064,
				"fsds_capacity_used_dfs":             1186058240,
				"fsds_capacity_used_non_dfs":         19568717824,
				"fsds_num_failed_volumes":            0,
				"jvm_gc_count":                       155,
				"jvm_gc_num_info_threshold_exceeded": 0,
				"jvm_gc_num_warn_threshold_exceeded": 0,
				"jvm_gc_time_millis":                 672,
				"jvm_log_error":                      1,
				"jvm_log_fatal":                      0,
				"jvm_log_info":                       257,
				"jvm_log_warn":                       2,
				"jvm_mem_heap_committed":             60500,
				"jvm_mem_heap_max":                   843,
				"jvm_mem_heap_used":                  18885.735,
				"jvm_threads_blocked":                0,
				"jvm_threads_new":                    0,
				"jvm_threads_runnable":               11,
				"jvm_threads_terminated":             0,
				"jvm_threads_timed_waiting":          25,
				"jvm_threads_waiting":                11,
				"rpc_call_queue_length":              0,
				"rpc_num_open_connections":           0,
				"rpc_processing_time_avg_time":       0,
				"rpc_queue_time_avg_time":            0,
				"rpc_queue_time_num_ops":             0,
				"rpc_received_bytes":                 7,
				"rpc_sent_bytes":                     187,
			},
		},
		"NameNode": {
			fixture: "testdata/namenode.json",
			want: map[string]float64{
				"fsns_blocks_total":                  15,
				"fsns_capacity_remaining":            65861697536,
				"fsns_capacity_total":                107351072768,
				"fsns_capacity_used":                 41489375232,
				"fsns_capacity_used_dfs":             2372116480,
				"fsns_capacity_used_non_dfs":         39117258752,
				"fsns_corrupt_blocks":                0,
				"fsns_files_total":                   12,
				"fsns_missing_blocks":                0,
				"fsns_num_dead_data_nodes":           0,
				"fsns_num_live_data_nodes":           2,
				"fsns_stale_data_nodes":              0,
				"fsns_total_load":                    2,
				"fsns_under_replicated_blocks":       0,
				"fsns_volume_failures_total":         0,
				"jvm_gc_count":                       1699,
				"jvm_gc_num_info_threshold_exceeded": 0,
				"jvm_gc_num_warn_threshold_exceeded": 0,
				"jvm_gc_time_millis":                 3483,
				"jvm_log_error":                      0,
				"jvm_log_fatal":                      0,
				"jvm_log_info":                       3382077,
				"jvm_log_warn":                       3378983,
				"jvm_mem_heap_committed":             67000,
				"jvm_mem_heap_max":                   843,
				"jvm_mem_heap_used":                  26603.287,
				"jvm_threads_blocked":                0,
				"jvm_threads_new":                    0,
				"jvm_threads_runnable":               7,
				"jvm_threads_terminated":             0,
				"jvm_threads_timed_waiting":          34,
				"jvm_threads_waiting":                6,
				"rpc_call_queue_length":              0,
				"rpc_num_open_connections":           2,
				"rpc_processing_time_avg_time":       0,
				"rpc_queue_time_avg_time":            58.13953488372093,
				"rpc_queue_time_num_ops":             585402,
				"rpc_received_bytes":                 240431351,
				"rpc_sent_bytes":                     25067414,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, string(readFile(t, tc.fixture)))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.InDeltaMapValues(t, tc.want, got, 1e-8)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_FirstRPCPort(t *testing.T) {
	// Only the JVM bean uses tag.ProcessName. Other beans can have unrelated tags of any type.
	c, _ := newTestCollector(t, `{"beans":[
        {"modelerType":"JvmMetrics","tag.ProcessName":"NameNode"},
        {"modelerType":"RpcActivityForPort9000","tag.ProcessName":5,"ReceivedBytes":17},
        {"modelerType":"RpcActivityForPort9001","ReceivedBytes":42}
    ]}`)
	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 17.0, got["rpc_received_bytes"])
}

func TestCollector_AbortAndRecover(t *testing.T) {
	fixture := string(readFile(t, "testdata/namenode.json"))
	for name, body := range map[string]string{
		"HTTP error":             "",
		"invalid JSON":           "invalid",
		"empty":                  `{"beans":[]}`,
		"only malformed metrics": `{"beans":[{"modelerType":"FSNamesystem","CapacityUsed":"bad"}]}`,
		"only opposite role":     `{"beans":[{"modelerType":"FSDatasetState","Capacity":7}]}`,
		"overflowing heap":       `{"beans":[{"modelerType":"JvmMetrics","MemHeapUsedM":1e308}]}`,
		"overflow after JVM metrics": `{"beans":[
            {"modelerType":"JvmMetrics","GcCount":1},
            {"modelerType":"RpcActivityForPort9000","RpcQueueTimeAvgTime":1e308}
        ]}`,
		"overflowing capacity": `{"beans":[
            {"modelerType":"FSNamesystem","CapacityUsed":1e308,"CapacityUsedNonDFS":1e308}
        ]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, setResponse := newTestCollector(t, fixture)
			require.NoError(t, c.Check(t.Context()))
			first, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq

			setResponse(body)
			_, err = collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			assert.Equal(t, seq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			count, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("jvm_gc_count", nil)
			require.True(t, ok)
			assert.Equal(t, first["jvm_gc_count"], count)

			setResponse(fixture)
			recovered, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, first, recovered)
		})
	}
}

func TestCollector_UnreachableEndpoint(t *testing.T) {
	fixture := readFile(t, "testdata/namenode.json")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(fixture)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(t.Context()))

	srv.Close()
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	require.Error(t, c.Check(t.Context()))
}

func TestCollector_CanceledRequest(t *testing.T) {
	c, _ := newTestCollector(t, string(readFile(t, "testdata/datanode.json")))
	require.NoError(t, c.Check(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_PartialJMX(t *testing.T) {
	full := string(readFile(t, "testdata/datanode.json"))
	c, setResponse := newTestCollector(t, full)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// The first scheduled poll has no JVM, a malformed dataset and two activity beans.
	// Detection still selects DataNode and only the first activity bean contributes.
	const partial = `{"beans":[
        {"modelerType":"FSDatasetState","Capacity":"bad"},
        {"modelerType":"FSNamesystem","CapacityTotal":100},
        {"modelerType":"DataNodeActivity-one","BytesRead":17,"BytesWritten":19},
        {"modelerType":"DataNodeActivity-two","BytesRead":42,"BytesWritten":43}
    ]}`
	setResponse(partial)
	first := collecttest.CollectPlan(t, c, engine)
	available := planValues(first)
	require.NotEmpty(t, available)
	got := map[string]float64{}
	c.MetricStore().Read().ForEachSeries(func(name string, _ metrix.LabelView, v float64) { got[name] = v })
	assert.Equal(t, map[string]float64{"dna_bytes_read": 17, "dna_bytes_written": 19}, got)

	setResponse(full)
	complete := planValues(collecttest.CollectPlan(t, c, engine))
	require.Greater(t, len(complete), len(available))

	// Outlast both chart expiry and metric-store retention, then recover without recreating charts.
	setResponse(partial)
	for range 25 {
		plan := collecttest.CollectPlan(t, c, engine)
		assertOnlyUpdates(t, plan)
		assert.Equal(t, available, planValues(plan))
	}
	setResponse(full)
	plan := collecttest.CollectPlan(t, c, engine)
	assertOnlyUpdates(t, plan)
	assert.Equal(t, complete, planValues(plan))
}

func planValues(plan chartengine.Plan) map[string]chartengine.UpdateDimensionValue {
	values := make(map[string]chartengine.UpdateDimensionValue)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				if !v.IsEmpty {
					values[update.ChartID+"/"+v.Name] = v
				}
			}
		}
	}
	return values
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, action)
	}
}

func newTestCollector(t *testing.T, initial string) (*Collector, func(string)) {
	t.Helper()
	var response atomic.Value
	response.Store(initial)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := response.Load().(string)
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL + "/jmx"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, func(body string) { response.Store(body) }
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
