// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, setup := range map[string]func(*Collector){
		"empty URL":  func(c *Collector) { c.URL = "" },
		"missing CA": func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			setup(c)
			require.Error(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	require.NoError(t, spec.Validate())
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/cockroachdb.conf")
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	// Alerts format ratios as percentages and range counts as numbers.
	for i, alert := range alerts {
		switch alert.Units {
		case "%":
			alerts[i].Units = "percentage"
			if alert.Name == "cockroachdb_open_file_descriptors_limit" {
				// The alert computes a percentage from a count and a chart variable.
				alerts[i].Units = "fd"
			}
		case "num":
			alerts[i].Units = "ranges"
		}
	}
	assert.NoError(
		t,
		collecttest.CheckHealthAlertsMatchMetadataMetrics(
			alerts,
			module.Metrics,
			collecttest.HealthAlertsCheck{
				ChartTemplate: template,
			},
		),
	)
}

const marker = "sql_restart_savepoint_count_internal 0\n"

func TestCollector_Check(t *testing.T) {
	c := testCollector(t, marker+"sys_uptime 100\n", marker+"sys_fd_open 3\n")
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"sys_fd_open": 3}, got)
}

func TestCollector_ScrapeFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		body    string
		refused bool
	}{
		"unrecognized endpoint": {body: string(readFile(t, "testdata/non_cockroachdb.txt"))},
		"no supported metrics":  {body: marker},
		"malformed":             {body: "hello and\n goodbye"},
		"not found":             {},
		"connection refused":    {refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			var c *Collector
			if tc.refused {
				srv := httptest.NewServer(http.NotFoundHandler())
				srv.Close()
				c = newCollectorAt(t, srv.URL)
			} else {
				c = testCollector(t, tc.body, tc.body)
			}
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	c := testCollector(t, marker+"sys_uptime 99\n")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := store.CycleController()
	cc.BeginCycle()
	err := c.Collect(ctx)
	cc.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, store.Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Collect(t *testing.T) {
	c := testCollector(t, string(readFile(t, "testdata/metrics.txt")))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Equal(t, metrix.CollectStatusSuccess, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
	expected := map[string]float64{
		"capacity":                                     64202351837184,
		"capacity_available":                           40402062147584,
		"capacity_unusable":                            23800157791684,
		"capacity_usable":                              40402194045500,
		"capacity_usable_used_percent":                 0.3264622605679772,
		"capacity_used":                                131897916,
		"capacity_used_percent":                        37070.744308490604,
		"keybytes":                                     6730852,
		"keycount":                                     119307,
		"livebytes":                                    81979227,
		"liveness_heartbeatfailures":                   2,
		"liveness_heartbeatsuccesses":                  2720,
		"liveness_livenodes":                           3,
		"queue_consistency_process_failure":            0,
		"queue_gc_process_failure":                     0,
		"queue_raftlog_process_failure":                0,
		"queue_raftsnapshot_process_failure":           0,
		"queue_replicagc_process_failure":              0,
		"queue_replicate_process_failure":              0,
		"queue_split_process_failure":                  0,
		"queue_tsmaintenance_process_failure":          0,
		"range_adds":                                   0,
		"range_merges":                                 0,
		"range_removes":                                0,
		"range_snapshots_generated":                    0,
		"range_snapshots_learner_applied":              0,
		"range_snapshots_normal_applied":               0,
		"range_snapshots_preemptive_applied":           0,
		"range_splits":                                 0,
		"ranges":                                       34,
		"ranges_overreplicated":                        0,
		"ranges_unavailable":                           0,
		"ranges_underreplicated":                       0,
		"rebalancing_queriespersecond":                 801.4446777604269,
		"rebalancing_writespersecond":                  213023.61755221986,
		"replicas":                                     34,
		"replicas_active":                              0,
		"replicas_leaders":                             7,
		"replicas_leaders_not_leaseholders":            0,
		"replicas_leaseholders":                        7,
		"replicas_quiescent":                           34,
		"requests_slow_latch":                          0,
		"requests_slow_lease":                          0,
		"requests_slow_raft":                           0,
		"rocksdb_block_cache_hit_rate":                 92104.2407288692,
		"rocksdb_block_cache_hits":                     94825,
		"rocksdb_block_cache_misses":                   8129,
		"rocksdb_block_cache_usage":                    39397184,
		"rocksdb_compactions":                          7,
		"rocksdb_flushes":                              13,
		"rocksdb_num_sstables":                         8,
		"rocksdb_read_amplification":                   1,
		"sql_bytesin":                                  0,
		"sql_bytesout":                                 0,
		"sql_conns":                                    0,
		"sql_ddl_count":                                0,
		"sql_ddl_started_count":                        0,
		"sql_delete_count":                             0,
		"sql_delete_started_count":                     0,
		"sql_distsql_flows_active":                     0,
		"sql_distsql_flows_queued":                     0,
		"sql_distsql_queries_active":                   0,
		"sql_failure_count":                            0,
		"sql_insert_count":                             0,
		"sql_insert_started_count":                     0,
		"sql_query_count":                              0,
		"sql_query_started_count":                      0,
		"sql_restart_savepoint_count":                  0,
		"sql_restart_savepoint_release_count":          0,
		"sql_restart_savepoint_release_started_count":  0,
		"sql_restart_savepoint_rollback_count":         0,
		"sql_restart_savepoint_rollback_started_count": 0,
		"sql_restart_savepoint_started_count":          0,
		"sql_savepoint_count":                          0,
		"sql_savepoint_started_count":                  0,
		"sql_select_count":                             0,
		"sql_select_started_count":                     0,
		"sql_txn_abort_count":                          0,
		"sql_txn_begin_count":                          0,
		"sql_txn_begin_started_count":                  0,
		"sql_txn_commit_count":                         0,
		"sql_txn_commit_started_count":                 0,
		"sql_txn_rollback_count":                       0,
		"sql_txn_rollback_started_count":               0,
		"sql_update_count":                             0,
		"sql_update_started_count":                     0,
		"sys_cgo_allocbytes":                           63363512,
		"sys_cgocalls":                                 577778,
		"sys_cpu_combined_percent_normalized":          851.8329571204728,
		"sys_cpu_sys_ns":                               154420000000,
		"sys_cpu_sys_percent":                          1403.0189881984256,
		"sys_cpu_user_ns":                              227620000000,
		"sys_cpu_user_percent":                         2004.3128402834652,
		"sys_fd_open":                                  47,
		"sys_fd_softlimit":                             1048576,
		"sys_gc_count":                                 279,
		"sys_gc_pause_ns":                              60700450,
		"sys_go_allocbytes":                            106576224,
		"sys_goroutines":                               235,
		"sys_host_disk_iopsinprogress":                 0,
		"sys_host_disk_read_bytes":                     43319296,
		"sys_host_disk_read_count":                     1176,
		"sys_host_disk_write_bytes":                    942080,
		"sys_host_disk_write_count":                    106,
		"sys_host_net_recv_bytes":                      234392325,
		"sys_host_net_recv_packets":                    593876,
		"sys_host_net_send_bytes":                      461746036,
		"sys_host_net_send_packets":                    644128,
		"sys_rss":                                      314691584,
		"sys_uptime":                                   12224,
		"sysbytes":                                     13327,
		"timeseries_write_bytes":                       82810041,
		"timeseries_write_errors":                      0,
		"timeseries_write_samples":                     845784,
		"txn_aborts":                                   1,
		"txn_commits":                                  7472,
		"txn_commits1PC":                               3206,
		"txn_restarts_asyncwritefailure":               0,
		"txn_restarts_possiblereplay":                  0,
		"txn_restarts_readwithinuncertainty":           0,
		"txn_restarts_serializable":                    0,
		"txn_restarts_txnaborted":                      0,
		"txn_restarts_txnpush":                         0,
		"txn_restarts_unknown":                         0,
		"txn_restarts_writetooold":                     0,
		"txn_restarts_writetoooldmulti":                0,
		"valbytes":                                     75527718,
		"valcount":                                     124081,
	}

	require.Len(t, got, len(expected))
	assert.InDeltaMapValues(t, expected, got, 0.000001)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Aggregation(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want map[string]float64
	}{
		"sum stores before calculating ratios": {
			body: `capacity{store="1"} 150
capacity{store="2"} 250
capacity_available{store="1"} 50
capacity_available{store="2"} 100
capacity_used{store="1"} 10
capacity_used{store="2"} 40
rocksdb_block_cache_hits{store="1"} 10
rocksdb_block_cache_hits{store="2"} 20
rocksdb_block_cache_misses{store="1"} 10
rocksdb_block_cache_misses{store="2"} 0
replicas{store="1"} 2
replicas{store="2"} 8
replicas_quiescent{store="1"} 1
replicas_quiescent{store="2"} 2
`,
			want: map[string]float64{
				"capacity": 400, "capacity_available": 150, "capacity_used": 50, "capacity_usable": 200,
				"capacity_unusable": 200, "capacity_used_percent": 62500, "capacity_usable_used_percent": 25000,
				"rocksdb_block_cache_hits": 30, "rocksdb_block_cache_misses": 10, "rocksdb_block_cache_hit_rate": 75000,
				"replicas": 10, "replicas_quiescent": 3, "replicas_active": 7,
			},
		},
		"fractional observations retain precision at the integer boundary": {
			body: "sys_cpu_user_percent 0.00015\nrebalancing_queriespersecond{store=\"1\"} 0.01\nrebalancing_queriespersecond{store=\"2\"} 0.02\n",
			want: map[string]float64{"sys_cpu_user_percent": 15, "rebalancing_queriespersecond": 30},
		},
		"nonfinite samples leave unrelated observations intact": {
			body: `sys_uptime 100
sys_cpu_user_percent NaN
rocksdb_block_cache_hits{store="1"} 8
rocksdb_block_cache_hits{store="2"} +Inf
rocksdb_block_cache_misses 2
replicas 4
replicas_quiescent -Inf
`,
			want: map[string]float64{"sys_uptime": 100, "rocksdb_block_cache_misses": 2, "replicas": 4},
		},
		"finite inputs overflow during aggregation": {
			body: `sys_uptime 100
sys_host_net_recv_bytes{node="1"} 1e308
sys_host_net_recv_bytes{node="2"} 1e308
`,
			want: map[string]float64{"sys_uptime": 100},
		},
		"overflow after scaling or calculating a percentage": {
			body: "sys_cpu_sys_percent 1e307\ncapacity 1e-310\ncapacity_available 100\ncapacity_used 0\n",
			want: map[string]float64{
				"capacity": 1e-310, "capacity_available": 100, "capacity_used": 0, "capacity_usable": 100,
				"capacity_unusable": -100, "capacity_usable_used_percent": 0,
			},
		},
		"measured zero": {
			body: "capacity 0\ncapacity_used 0\ncapacity_available 0\nrocksdb_block_cache_hits 0\nrocksdb_block_cache_misses 0\n",
			want: map[string]float64{
				"capacity": 0, "capacity_available": 0, "capacity_used": 0, "capacity_usable": 0,
				"capacity_unusable": 0, "capacity_used_percent": 0, "capacity_usable_used_percent": 0,
				"rocksdb_block_cache_hits": 0, "rocksdb_block_cache_misses": 0, "rocksdb_block_cache_hit_rate": 0,
			},
		},
		"quiescent count alone cannot determine active replicas": {
			body: "replicas_quiescent 3\n",
			want: map[string]float64{"replicas_quiescent": 3},
		},
		"only usable capacity known": {
			body: "capacity_available 12\ncapacity_used 4\nrocksdb_block_cache_hits 0\nreplicas 4\n",
			want: map[string]float64{"capacity_available": 12, "capacity_used": 4, "capacity_usable": 16, "capacity_usable_used_percent": 25000, "rocksdb_block_cache_hits": 0, "replicas": 4},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, marker+tc.body)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCollector_ChartValues(t *testing.T) {
	c := testCollector(t, marker+`rocksdb_block_cache_hits 1
rocksdb_block_cache_misses 2
sys_host_net_recv_bytes 1250
sys_host_net_send_bytes 500
`)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	engine := testEngine(t, c)
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	defer attempt.Abort()

	// Check the emitted scale independently of the collection interval.
	type reading struct {
		unit, algorithm string
		value           float64
	}
	dims := make(map[string]chartengine.CreateDimensionAction)
	got := make(map[string]reading)
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateDimensionAction:
			if a.ChartMeta.Units == "percentage" || a.ChartMeta.Units == "kilobits" {
				dims[a.Name] = a
			}
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				dim, ok := dims[v.Name]
				if !ok || dim.ChartID != a.ChartID {
					continue
				}
				require.False(t, v.IsEmpty)
				value := float64(v.Int64) * float64(dim.Multiplier) / float64(dim.Divisor)
				got[v.Name] = reading{dim.ChartMeta.Units, string(dim.Algorithm), value}
			}
		}
	}
	assert.Equal(t, map[string]reading{
		"hit rate": {"percentage", "absolute", 33.333},
		"received": {"kilobits", "incremental", 10},
		"sent":     {"kilobits", "incremental", -4},
	}, got)
}

func testEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New(chartengine.WithRuntimeStore(nil))
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func TestCollector_GapsAndRecovery(t *testing.T) {
	const full = marker + "sys_fd_open 3\nsys_fd_softlimit 100\n"
	responses := []string{full, ""}
	// Exceed both the default chart expiry and the store retention window.
	for range 12 {
		responses = append(responses, marker+"sys_uptime 1\n")
	}
	responses = append(responses, full)
	c := testCollector(t, responses...)
	engine := testEngine(t, c)
	var first, last []chartengine.UpdateChartAction
	for i, body := range responses {
		got, err := collecttest.CollectScalarSeries(c)
		if body == "" {
			require.Error(t, err)
			assert.EqualValues(t, 1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			continue
		}
		require.NoError(t, err)
		if body != full {
			require.Equal(t, map[string]float64{"sys_uptime": 1}, got)
		}
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		for _, action := range attempt.Plan().Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("cycle %d retired a fixed series: %v", i, a)
			case chartengine.UpdateChartAction:
				if len(a.Variables) > 0 {
					switch i {
					case 0:
						first = append(first, a)
					case len(responses) - 1:
						last = append(last, a)
					default:
						t.Fatalf("variable replayed on missing cycle %d", i)
					}
				}
			}
		}
		require.NoError(t, attempt.Commit())
	}
	require.NotEmpty(t, first)
	assert.Equal(t, []chartengine.UpdateVariableValue{{Name: "sys_fd_softlimit", Value: 100}}, first[0].Variables)
	assert.Equal(t, first, last)
}

func testCollector(t *testing.T, bodies ...string) *Collector {
	t.Helper()
	replies := make(chan string, len(bodies))
	for _, body := range bodies {
		replies <- body
	}
	close(replies)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := <-replies
		if !ok {
			t.Error("unexpected scrape")
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return newCollectorAt(t, srv.URL)
}

func newCollectorAt(t *testing.T, url string) *Collector {
	t.Helper()
	creator, ok := collectorapi.DefaultRegistry.Lookup("cockroachdb")
	require.True(t, ok)
	c := creator.CreateV2().(*Collector)
	c.UpdateEvery = creator.Defaults.UpdateEvery
	c.URL = url
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
