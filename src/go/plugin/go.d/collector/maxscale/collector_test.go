// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestArtifacts(t *testing.T) {
	c := New()
	tpl := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, tpl)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), tpl, nil)

	// The configuration form suggests a retry interval for jobs created in the UI.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["maxscale"], c.Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		configure func(*Collector)
		wantErr   bool
	}{
		"default": {},
		"missing URL": {
			configure: func(c *Collector) { c.URL = "" },
			wantErr:   true,
		},
		"missing CA certificate": {
			configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr:   true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Cleanup(t.Context())
			if test.configure != nil {
				test.configure(c)
			}
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, _ := newTestCollector(t)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	readings := collectGlobals(t, c)
	assert.Equal(t, map[string]float64{
		"uptime":                     61298,
		"threads_reads":              68359,
		"threads_writes":             0,
		"threads_errors":             0,
		"threads_accepts":            0,
		"threads_hangups":            0,
		"threads_sessions":           0,
		"threads_zombies":            0,
		"threads_current_fds":        3,
		"threads_qc_cache_hits":      0,
		"threads_qc_cache_misses":    0,
		"threads_qc_cache_evictions": 0,
		"threads_qc_cache_inserts":   0,
		"threads_active":             1,
		"threads_draining":           0,
		"threads_dormant":            0,
	}, readings)
	labels := metrix.Labels{"server": "kek", "address": "127.0.0.1:3306"}
	r := c.MetricStore().Read()
	connections, ok := r.Value("server_connections", labels)
	require.True(t, ok)
	assert.Zero(t, connections)
	states, ok := r.StateSet("server_state", labels)
	require.True(t, ok)
	assert.True(t, states.States["down"])
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_ThreadTotals(t *testing.T) {
	c, respond := newTestCollector(t)
	respond("/maxscale/threads", `{"data":[
        {"attributes":{"stats":{"state":"Active","reads":27,"writes":5,"errors":3,"hangups":1,"accepts":4,
            "sessions":10,"zombies":1,"current_descriptors":4,
            "query_classifier_cache":{"hits":19,"misses":9,"inserts":3,"evictions":7}}}},
        {"attributes":{"stats":{"state":"Draining","reads":8,"writes":2,"errors":6,"hangups":1,"accepts":3,
            "sessions":2,"zombies":3,"current_descriptors":7,
            "query_classifier_cache":{"hits":1,"misses":2,"inserts":6,"evictions":1}}}},
        {"attributes":{"stats":{"state":"Active"}}},
        {"attributes":{"stats":{"state":"Dormant"}}},
        {"attributes":{"stats":{"state":"Unknown","sessions":1}}}
    ]}`)
	assert.Equal(t, map[string]float64{
		"uptime":                     61298,
		"threads_reads":              35,
		"threads_writes":             7,
		"threads_accepts":            7,
		"threads_errors":             9,
		"threads_hangups":            2,
		"threads_sessions":           13,
		"threads_zombies":            4,
		"threads_current_fds":        11,
		"threads_qc_cache_hits":      20,
		"threads_qc_cache_misses":    11,
		"threads_qc_cache_evictions": 8,
		"threads_qc_cache_inserts":   9,
		"threads_active":             2,
		"threads_draining":           1,
		"threads_dormant":            1,
	}, collectGlobals(t, c))
}

func TestCollector_ServerState(t *testing.T) {
	for name, test := range map[string]struct {
		state  string
		active []string
	}{
		"single": {state: "Down", active: []string{"down"}},
		"master": {state: "Master, Running", active: []string{"master", "running"}},
		"multi-word": {
			state:  "Relay Master, Slave, Binlog Relay, Running",
			active: []string{"relay_master", "slave", "binlog_relay", "running"},
		},
		"maintenance":            {state: "Maintenance, Draining", active: []string{"maintenance", "draining"}},
		"whitespace and unknown": {state: " Drained,Synced,Unknown,  Synced ", active: []string{"drained", "synced"}},
		"unknown":                {state: "Unknown"},
		"empty":                  {},
	} {
		t.Run(name, func(t *testing.T) {
			c, respond := newTestCollector(t)
			respond("/servers", fmt.Sprintf(`{"data":[{"id":"db","attributes":{"state":%q}}]}`, test.state))
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			p, ok := c.MetricStore().Read().StateSet("server_state", metrix.Labels{"server": "db", "address": ":0"})
			require.True(t, ok)
			var active []string
			for state, enabled := range p.States {
				if enabled {
					active = append(active, state)
				}
			}
			assert.ElementsMatch(t, test.active, active)
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, test := range map[string]struct {
		path, body string
	}{
		"missing global data": {path: "/maxscale", body: `{"other":{}}`},
		"invalid JSON":        {path: "/maxscale", body: "invalid"},
		"not found":           {path: "/maxscale"},
		"invalid threads":     {path: "/maxscale/threads", body: `{"data":false}`},
		"invalid servers":     {path: "/servers", body: "invalid"},
		"connection refused":  {},
	} {
		t.Run(name, func(t *testing.T) {
			c, respond := newTestCollector(t)
			respond(test.path, test.body)
			require.Error(t, c.Check(t.Context()))
			collectFailure(t, c, t.Context())
		})
	}
}

func TestCollector_Cancelled(t *testing.T) {
	c, _ := newTestCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, collectFailure(t, c, ctx), context.Canceled)
}

func collectFailure(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	before := store.Read().CollectMeta()
	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.Error(t, err)
	after := store.Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
	return err
}

func collectGlobals(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	readings := make(map[string]float64)
	for key, value := range series {
		name, _, _ := strings.Cut(key, "{")
		if !strings.HasPrefix(name, "server_") {
			readings[name] = value
		}
	}
	return readings
}

func newTestCollector(t *testing.T) (*Collector, func(path, body string)) {
	t.Helper()
	fixtures := map[string][]byte{
		"/maxscale":         readFile(t, "testdata/v24.02.3/maxscale.json"),
		"/maxscale/threads": readFile(t, "testdata/v24.02.3/maxscale_threads.json"),
		"/servers":          readFile(t, "testdata/v24.02.3/servers.json"),
	}
	type response struct{ path, body string }
	var override atomic.Pointer[response]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := fixtures[r.URL.Path]
		if v := override.Load(); v != nil && r.URL.Path == v.path {
			data = []byte(v.body)
		}
		if len(data) == 0 {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, func(path, body string) {
		if path == "" {
			srv.Close()
			return
		}
		override.Store(&response{path: path, body: body})
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
