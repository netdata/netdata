// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		url      string
		password string
		wantErr  string
	}{
		"valid":                    {url: New().URL, password: "fixture"},
		"default without password": {url: New().URL, wantErr: "password not set"},
		"missing URL":              {password: "fixture", wantErr: "url not set"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL, c.Password = test.url, test.password
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func collectedValues(c *Collector) map[string]float64 {
	values := make(map[string]float64)
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	reader.ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		values[name] = value
	})
	return values
}

func TestCollector_Collect(t *testing.T) {
	data := readFile(t, "testdata/v6.0.5/stats_summary.json")
	c, api := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(data)
	})
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	before := time.Now().Unix()
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	after := time.Now().Unix()
	assert.EqualValues(t, 1, api.logins.Load())
	assert.EqualValues(t, 1, api.checks.Load())

	got := collectedValues(c)
	const lastUpdate = 1741494842
	age, ok := got["gravity_last_update_seconds_ago"]
	require.True(t, ok)
	assert.GreaterOrEqual(t, age, float64(before-lastUpdate))
	assert.LessOrEqual(t, age, float64(after-lastUpdate))
	delete(got, "gravity_last_update_seconds_ago")

	want := map[string]float64{
		"clients_active":                2,
		"gravity_domains_being_blocked": 131270,
		"queries_blocked":               1,
		"queries_cached":                204,
		"queries_forwarded":             45,
		"queries_percent_blocked":       1100,
		"queries_total":                 249,
	}
	// Read the breakdowns independently of the collector's typed response and field mapping.
	var fixture struct {
		Queries struct {
			Types, Status, Replies map[string]float64
		}
	}
	require.NoError(t, json.Unmarshal(data, &fixture))
	delete(fixture.Queries.Replies, "BLOB") // FTL reports BLOB but the collector has never charted it.
	for group, counts := range map[string]map[string]float64{
		"types":   fixture.Queries.Types,
		"status":  fixture.Queries.Status,
		"replies": fixture.Queries.Replies,
	} {
		for name, value := range counts {
			want["queries_"+group+"_"+name] = value
		}
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		wrongPassword bool
		status        int
		body          string
		wantErr       string
	}{
		"wrong password":      {wrongPassword: true, wantErr: "401"},
		"summary unavailable": {status: http.StatusBadGateway, wantErr: "502"},
		"invalid JSON":        {body: "{", wantErr: "get stats summary"},
		"null took":           {body: `{"took":null}`, wantErr: "unexpected response"},
		"missing took":        {body: `{"queries":{"total":23}}`, wantErr: "unexpected response"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				_, _ = io.WriteString(w, test.body)
			})
			if test.wrongPassword {
				c.Password = "wrong"
			}
			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_SummaryUnauthorized(t *testing.T) {
	var polls atomic.Int32
	c, api := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		if polls.Add(1) == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"took":0,"clients":{"active":3}}`)
	})
	require.NoError(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "401")
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	assert.EqualValues(t, 1, api.logins.Load())

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 3.0, got["clients_active"])
	assert.EqualValues(t, 2, api.logins.Load())
	assert.EqualValues(t, 1, api.checks.Load())
}

func TestCollector_GravityLastUpdate(t *testing.T) {
	var unknown atomic.Bool
	c, _ := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		if unknown.Load() {
			_, _ = io.WriteString(w, `{"took":0,"gravity":{"domains_being_blocked":42,"last_update":0}}`)
			return
		}
		_, _ = io.WriteString(w, `{"took":0,"gravity":{"domains_being_blocked":42,"last_update":1741494842}}`)
	})
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	checkPoll := func(missing bool) {
		t.Helper()
		unknown.Store(missing)
		plan := collecttest.CollectPlan(t, c, engine)
		values := collectedValues(c)
		age, ok := values["gravity_last_update_seconds_ago"]
		require.True(t, ok)
		assert.Equal(t, missing, math.IsNaN(age))
		assert.Equal(t, 42.0, values["gravity_domains_being_blocked"])

		var gaps int
		for _, act := range plan.Actions {
			switch a := act.(type) {
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected removal: %v", a)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						gaps++
					}
				}
			}
		}
		if missing {
			assert.Equal(t, 1, gaps)
		} else {
			assert.Zero(t, gaps)
		}
	}

	checkPoll(true) // The first scheduled poll can lack the value seen during detection.
	checkPoll(false)
	for range 6 { // Longer than the default chart expiry.
		checkPoll(true)
	}
	checkPoll(false)
}

func TestCollector_Cancellation(t *testing.T) {
	c, _ := newTestCollector(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected summary request") })
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

type testAPI struct {
	logins atomic.Int32
	checks atomic.Int32
}

func newTestCollector(t *testing.T, summary http.HandlerFunc) (*Collector, *testAPI) {
	t.Helper()
	api := &testAPI{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/auth", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Password != "fixture" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		api.logins.Add(1)
		_, _ = io.WriteString(w, `{"session":{"valid":true,"sid":"test-sid","csrf":"test-csrf"}}`)
	})
	authorized := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-FTL-SID") != "test-sid" || r.Header.Get("X-FTL-CSRF") != "test-csrf" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("GET /api/auth", authorized(func(w http.ResponseWriter, _ *http.Request) {
		api.checks.Add(1)
		_, _ = io.WriteString(w, `{"session":{"valid":true}}`)
	}))
	mux.HandleFunc("GET /api/stats/summary", authorized(summary))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	c.Password = "fixture"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, api
}
