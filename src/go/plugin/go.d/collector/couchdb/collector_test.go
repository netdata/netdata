// SPDX-License-Identifier: GPL-3.0-or-later

package couchdb

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"default":      {},
		"missing URL":  {prepare: func(c *Collector) { c.URL = "" }, wantErr: "'url' not set"},
		"missing node": {prepare: func(c *Collector) { c.Node = "" }, wantErr: "'node' not set"},
		"invalid TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: "init HTTP client",
		},
		"duplicate database": {
			prepare: func(c *Collector) { c.Databases = "db1 db2\tdb1" },
			wantErr: `database "db1" is listed more than once`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, c.MetricStore())
			}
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

func TestCollector_Check(t *testing.T) {
	const notAdmin = `{"error":"unauthorized","reason":"You are not a server admin."}`
	tests := map[string]struct {
		root    string
		tasks   string
		denied  bool
		closed  bool
		wantErr string
	}{
		"one working endpoint": {root: `{"couchdb":"Welcome"}`, tasks: "[]"},
		"not CouchDB":          {root: `{"couchdb":"other"}`, tasks: "[]", wantErr: "not a CouchDB endpoint"},
		"welcome only": {
			root:    `{"couchdb":"Welcome"}`,
			wantErr: "no CouchDB metrics collected: GET",
		},
		"null task list": {root: `{"couchdb":"Welcome"}`, tasks: "null", wantErr: "returned null"},
		"not an admin": {
			root:    `{"couchdb":"Welcome"}`,
			denied:  true,
			wantErr: "returned HTTP status code: 401 (error 'unauthorized', reason 'You are not a server admin.')",
		},
		"invalid data":       {root: "hello", wantErr: "check CouchDB welcome page"},
		"404":                {wantErr: "returned HTTP status code: 404"},
		"connection refused": {closed: true, wantErr: "connection refused"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/" && test.root != "":
					_, _ = io.WriteString(w, test.root)
				case r.URL.Path == "/_active_tasks" && test.tasks != "":
					_, _ = io.WriteString(w, test.tasks)
				case test.denied:
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, notAdmin)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			if test.closed {
				srv.Close()
			}
			c := New()
			c.URL = srv.URL
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(context.Background()) })
			err := c.Check(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				assert.NotContains(t, err.Error(), "\n", "a line break splits the log entry")
			} else {
				assert.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, "db1  db2", nil)
	require.NoError(t, c.Check(t.Context()))

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, map[string]float64{
		"node_database_reads":              1,
		"node_database_writes":             14,
		"node_view_reads":                  1,
		"node_open_os_files":               1,
		"node_jobs_running":                1,
		"node_jobs_pending":                1,
		"node_jobs_crashed":                1,
		"method_COPY":                      1,
		"method_DELETE":                    1,
		"method_GET":                       75544,
		"method_HEAD":                      1,
		"method_OPTIONS":                   1,
		"method_POST":                      15,
		"method_PUT":                       3,
		"response_200":                     75294,
		"response_201":                     15,
		"response_202":                     1,
		"response_204":                     1,
		"response_206":                     1,
		"response_301":                     1,
		"response_302":                     1,
		"response_304":                     1,
		"response_400":                     1,
		"response_401":                     20,
		"response_403":                     1,
		"response_404":                     225,
		"response_406":                     1,
		"response_409":                     1,
		"response_412":                     3,
		"response_413":                     1,
		"response_414":                     1,
		"response_415":                     1,
		"response_416":                     1,
		"response_417":                     1,
		"response_500":                     1,
		"response_501":                     1,
		"response_503":                     1,
		"class_2xx":                        75312,
		"class_3xx":                        3,
		"class_4xx":                        258,
		"class_5xx":                        3,
		"tasks_indexer":                    2,
		"tasks_database_compaction":        1,
		"tasks_replication":                1,
		"tasks_view_compaction":            1,
		"system_memory_atom":               504433,
		"system_memory_binary":             297696,
		"system_memory_code":               11252688,
		"system_memory_ets":                1579120,
		"system_memory_processes":          9161448,
		"system_memory_other":              20427855,
		"system_os_proc_count":             1,
		"system_process_count":             296,
		"system_peak_msg_queue":            2,
		"system_reductions":                43211228312,
		"system_internal_replication_jobs": 1,
		"db1/db_sizes_file":                74115,
		"db1/db_sizes_external":            588,
		"db1/db_sizes_active":              2818,
		"db1/db_doc_count":                 14,
		"db1/db_doc_del_count":             1,
		"db2/db_sizes_file":                7415,
		"db2/db_sizes_external":            288,
		"db2/db_sizes_active":              1818,
		"db2/db_doc_count":                 15,
		"db2/db_doc_del_count":             1,
	}, readings(c))
}

func TestCollector_EndpointFailures(t *testing.T) {
	var failed atomic.Bool
	c := newTestCollector(t, "db1 db2", func(w http.ResponseWriter, r *http.Request) bool {
		if !failed.Load() {
			return false
		}
		switch r.URL.Path {
		case "/_node/_local/_stats":
			w.WriteHeader(http.StatusNotFound)
		case "/_active_tasks":
			// A decode error after a valid record must discard the whole response.
			_, _ = io.WriteString(w, `[{"type":"indexer"},{"type":42}]`)
		case "/_dbs_info":
			_, _ = io.WriteString(w, `[{"key":"db2","error":"not_found"},{"key":"db1","info":{"doc_count":21}}]`)
		default:
			return false
		}
		return true
	})
	require.NoError(t, c.Check(t.Context()))
	failed.Store(true)
	engine := collecttest.NewChartEngine(t, c)
	first := collecttest.CollectPlan(t, c, engine)
	initial := readings(c)
	assert.Equal(t, float64(21), initial["db1/db_doc_count"])
	assert.Equal(t, float64(296), initial["system_process_count"])
	for _, key := range []string{"node_database_reads", "class_4xx", "method_GET", "tasks_indexer", "db2/db_doc_count"} {
		assert.True(t, math.IsNaN(initial[key]), key)
	}

	// Longer than both default chart expiry and metric retention.
	gaps := gapCount(first)
	require.Positive(t, gaps)
	for range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		assertOnlyUpdates(t, plan)
		assert.Equal(t, gaps, gapCount(plan))
	}
	failed.Store(false)
	recovered := collecttest.CollectPlan(t, c, engine)
	assertOnlyUpdates(t, recovered)
	assert.Zero(t, gapCount(recovered))
	assert.Equal(t, float64(15), readings(c)["db2/db_doc_count"])
}

func TestCollector_EmptyTasks(t *testing.T) {
	for name, body := range map[string]string{
		"empty":          "[]",
		"untracked task": `[{"type":"another_task"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, "", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/_active_tasks" {
					return false
				}
				_, _ = io.WriteString(w, body)
				return true
			})
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			tasks := map[string]float64{}
			for key, v := range readings(c) {
				if strings.HasPrefix(key, "tasks_") {
					tasks[key] = v
				}
			}
			assert.Equal(t, map[string]float64{"tasks_indexer": 0, "tasks_database_compaction": 0,
				"tasks_replication": 0, "tasks_view_compaction": 0}, tasks)
		})
	}
}

func TestCollector_DatabaseDimensions(t *testing.T) {
	c := newTestCollector(t, "db/one\tdb_one missing", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/_dbs_info" {
			return false
		}
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"keys":["db/one","db_one","missing"]}`, string(body))
		_, _ = io.WriteString(
			w,
			`[{"key":"db_one","info":{"doc_count":5}},{"key":"unrequested","info":{"doc_count":9}},{"key":"db/one","info":{"doc_count":3}}]`,
		)
		return true
	})
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	var dbCharts int
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Empty(t, a.Labels)
		case chartengine.UpdateChartAction:
			names := map[string]bool{}
			for _, v := range a.Values {
				names[v.Name] = !v.IsEmpty
			}
			assert.NotContains(t, names, "unrequested")
			if _, ok := names["db/one"]; ok {
				dbCharts++
				assert.Equal(t, map[string]bool{"db/one": true, "db_one": true, "missing": false}, names)
			}
		}
	}
	assert.Positive(t, dbCharts)
	got := readings(c)
	assert.Equal(t, float64(3), got["db/one/db_doc_count"])
	assert.Equal(t, float64(5), got["db_one/db_doc_count"])
}

func TestCollector_AbortAndRecover(t *testing.T) {
	var offline atomic.Bool
	c := newTestCollector(t, "db1", func(w http.ResponseWriter, r *http.Request) bool {
		if !offline.Load() {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})

	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	before := readings(c)
	offline.Store(true)
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	meta := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
	assert.EqualValues(t, 1, meta.LastSuccessSeq)
	assert.Empty(t, readings(c))
	assert.Equal(t, before, readings(c, metrix.ReadRaw()))

	offline.Store(false)
	assertOnlyUpdates(t, collecttest.CollectPlan(t, c, engine))
	assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newTestCollector(t, "", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/_active_tasks" {
			return false
		}
		cancel()
		return true
	})
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_Artifacts(t *testing.T) {
	creator := collectorapi.DefaultRegistry["couchdb"]
	require.NotNil(t, creator.CreateV2)
	c := creator.CreateV2().(*Collector)
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, nil)
	// Keep the existing form defaults distinct from the job scheduler's defaults.
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config, "update_every", "autodetection_retry")
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func newTestCollector(
	t *testing.T,
	databases string,
	override func(http.ResponseWriter, *http.Request) bool,
) *Collector {
	t.Helper()
	fixtures := map[string][]byte{
		"/":                     readFile(t, "testdata/v3.1.1/root.json"),
		"/_node/_local/_stats":  readFile(t, "testdata/v3.1.1/node_stats.json"),
		"/_node/_local/_system": readFile(t, "testdata/v3.1.1/node_system.json"),
		"/_active_tasks":        readFile(t, "testdata/v3.1.1/active_tasks.json"),
		"/_dbs_info":            readFile(t, "testdata/v3.1.1/dbs_info.json"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if override != nil && override(w, r) {
			return
		}
		if r.URL.Path == "/_dbs_info" && databases == "" {
			t.Error("requested databases without configured keys")
		}
		if data, ok := fixtures[r.URL.Path]; ok {
			_, _ = w.Write(data)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	c.Databases = databases
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readings(c *Collector, opts ...metrix.ReadOption) map[string]float64 {
	values := map[string]float64{}
	c.MetricStore().
		Read(append(opts, metrix.ReadFlatten())...).
		ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
			if db, ok := labels.Get("database"); ok {
				name = db + "/" + name
			}
			values[name] = v
		})
	return values
}

func gapCount(plan chartengine.Plan) int {
	n := 0
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				if v.IsEmpty {
					n++
				}
			}
		}
	}
	return n
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	require.NotEmpty(t, plan.Actions)
	for _, action := range plan.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, action)
	}
}
