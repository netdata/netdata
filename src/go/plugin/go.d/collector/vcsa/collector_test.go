// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		configure func(*Collector)
	}{
		"no URL":         {configure: func(c *Collector) { c.URL = "" }},
		"no username":    {configure: func(c *Collector) { c.Username = "" }},
		"no password":    {configure: func(c *Collector) { c.Password = "" }},
		"invalid TLS CA": {configure: func(c *Collector) { c.TLSCA = "testdata/missing-ca" }},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL, c.Username, c.Password = "https://example.test", "user", "fixture"
			test.configure(c)
			require.Error(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_CheckAndCleanup(t *testing.T) {
	tests := map[string]struct {
		failLogin bool
		failPing  bool
		health    func(string) string
		wantErr   string
	}{
		"healthy": {},
		"one component available": {health: func(component string) string {
			if component == "mem" {
				return "gray"
			}
			return ""
		}},
		"login failed":      {failLogin: true, wantErr: "login"},
		"ping failed":       {failPing: true, wantErr: "ping"},
		"all checks failed": {health: func(string) string { return "" }, wantErr: "all health checks failed"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			api := &testAppliance{
				failLogin: test.failLogin,
				health:    test.health,
			}
			api.failPing.Store(test.failPing)
			c := newTestCollector(t, api)
			err := c.Check(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.EqualValues(t, 1, api.logins.Load())
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.EqualValues(t, 1, api.logouts.Load())
		})
	}
}

func TestCollector_CleanupClosesConnections(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewUnstartedServer(&testAppliance{})
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		switch state {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()

	c := New()
	c.URL, c.Username, c.Password = srv.URL, "user", "fixture"
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	require.Positive(t, open.Load())

	c.Cleanup(t.Context())
	assert.Eventually(t, func() bool { return open.Load() == 0 }, time.Second, 10*time.Millisecond)
}

func TestCollector_Collect(t *testing.T) {
	responses := map[string]string{
		"system":            "green",
		"applmgmt":          "red",
		"load":              "yellow",
		"mem":               "orange",
		"swap":              "gray",
		"database-storage":  "unexpected",
		"storage":           "red",
		"software-packages": "yellow",
	}
	api := &testAppliance{
		health: func(component string) string { return responses[component] },
	}
	c := newTestCollector(t, api)
	require.NoError(t, c.Check(t.Context()))
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.EqualValues(t, 2, api.pings.Load())
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	var active []string
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, v float64) {
		if v == 1 {
			active = append(active, name)
		} else {
			assert.Zero(t, v, name)
		}
	})
	// Software updates do not have a yellow state, unlike the other checks.
	assert.ElementsMatch(t, []string{
		"system_status_green", "applmgmt_status_red", "load_status_yellow", "mem_status_orange",
		"swap_status_gray", "database_storage_status_unknown", "storage_status_red", "software_packages_status_unknown",
	}, active)
}

func TestCollector_PartialHealth(t *testing.T) {
	var unavailable atomic.Bool
	api := &testAppliance{
		health: func(component string) string {
			if component == "software-packages" {
				if unavailable.Load() {
					return ""
				}
				return "orange"
			}
			return "green"
		},
	}
	c := newTestCollector(t, api)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Fail on the first poll, recover, then stay unavailable beyond normal chart and series expiry.
	var affected string
	poll := func(fail bool) {
		t.Helper()
		unavailable.Store(fail)
		plan := collecttest.CollectPlan(t, c, engine)
		var gaps, orange []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected retirement: %v", a)
			case chartengine.UpdateChartAction:
				require.NotEmpty(t, a.Values)
				if a.Values[0].IsEmpty {
					gaps = append(gaps, a.ChartID)
				}
				for _, v := range a.Values {
					assert.Equal(t, a.Values[0].IsEmpty, v.IsEmpty, a.ChartID)
					if v.Name == "orange" && v.Int64 == 1 {
						orange = append(orange, a.ChartID)
					}
				}
			}
		}
		if fail {
			require.Len(t, gaps, 1)
			if affected == "" {
				affected = gaps[0]
			}
			assert.Equal(t, affected, gaps[0])
			assert.Empty(t, orange)
		} else {
			assert.Empty(t, gaps)
			assert.Equal(t, []string{affected}, orange)
		}
	}
	poll(true)
	poll(false)
	for range 12 {
		poll(true)
	}
	poll(false)
}

func TestCollector_CollectFailure(t *testing.T) {
	tests := map[string]struct {
		failPing bool
		cancel   bool
	}{
		"ping failed":                   {failPing: true},
		"all checks failed":             {},
		"canceled during health checks": {cancel: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var failing atomic.Bool
			api := &testAppliance{
				health: func(component string) string {
					if failing.Load() && !test.failPing {
						if !test.cancel {
							return ""
						}
						if component == "load" {
							cancel()
						}
					}
					return "green"
				},
			}
			c := newTestCollector(t, api)
			require.NoError(t, c.Check(ctx))
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)

			failing.Store(true)
			api.failPing.Store(test.failPing)
			store, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			before := store.Read().CollectMeta()
			cycle := store.CycleController()
			cycle.BeginCycle()
			err := c.Collect(ctx)
			cycle.AbortCycle()
			require.Error(t, err)
			switch {
			case test.cancel:
				assert.ErrorIs(t, err, context.Canceled)
			case test.failPing:
				assert.ErrorContains(t, err, "ping")
			default:
				assert.ErrorContains(t, err, "all health checks failed")
			}
			after := store.Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)

			failing.Store(false)
			api.failPing.Store(false)
			collecttest.CollectPlan(t, c, engine)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func newTestCollector(t *testing.T, api *testAppliance) *Collector {
	t.Helper()
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	c := New()
	c.URL, c.Username, c.Password = srv.URL, "user", "fixture"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type testAppliance struct {
	logins, pings, logouts atomic.Int32
	failLogin              bool
	failPing               atomic.Bool
	health                 func(string) string
}

func (api *testAppliance) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/rest/com/vmware/cis/session" {
		switch {
		case r.Method == http.MethodDelete:
			api.logouts.Add(1)
		case r.Method != http.MethodPost:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case r.URL.RawQuery == "":
			api.logins.Add(1)
			if api.failLogin {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"value":"fixture"}`))
		default:
			api.pings.Add(1)
			if api.failPing.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		}
		return
	}

	component, ok := strings.CutPrefix(r.URL.Path, "/rest/appliance/health/")
	if !ok || r.Header.Get("vmware-api-session-id") != "fixture" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	status := "green"
	if api.health != nil {
		status = api.health(component)
	}
	if status == "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"value": status})
}
