// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"context"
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
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{},
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		url     string
		repos   []string
		wantErr []string
	}{
		"invalid URL":        {"http://%", []string{"org/app"}, []string{"URL"}},
		"valid":              {"http://localhost", []string{"org/app.one", "org/app.two"}, nil},
		"empty URL":          {"", []string{"org/app"}, []string{"url not set"}},
		"no repositories":    {"http://localhost", nil, []string{"repositories not set"}},
		"blank repository":   {"http://localhost", []string{"org/app", "  "}, []string{"empty"}},
		"no namespace":       {"http://localhost", []string{"nginx"}, []string{`"nginx"`, "namespace/name", "library/nginx"}},
		"empty namespace":    {"http://localhost", []string{"/nginx"}, []string{"namespace/name"}},
		"empty name":         {"http://localhost", []string{"nginx/"}, []string{"namespace/name"}},
		"registry prefix":    {"http://localhost", []string{"docker.io/netdata/netdata"}, []string{"namespace/name"}},
		"trailing slash":     {"http://localhost", []string{"library/nginx/"}, []string{"namespace/name"}},
		"duplicate":          {"http://localhost", []string{"org/app", "org/app"}, []string{"duplicate"}},
		"chart ID collision": {"http://localhost", []string{"org/app.one", "org/app_one"}, []string{"org/app.one", "org/app_one", "separate jobs"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Cleanup(t.Context())
			c.URL, c.Repositories = tc.url, tc.repos
			err := c.Init(t.Context())
			if tc.wantErr == nil {
				require.NoError(t, err)
			}
			for _, msg := range tc.wantErr {
				assert.ErrorContains(t, err, msg)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func testCollector(t *testing.T, handler http.HandlerFunc, repos ...string) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL + "/v2/repositories/"
	c.Repositories = repos
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func TestCollector_Collect(t *testing.T) {
	// The paths deliberately differ from the response names. The first two also exercise
	// the ID boundary between the total and rate views of a repository's pulls.
	responses := map[string][]byte{
		"/v2/repositories/org/app":      readFile(t, "testdata/repo1.txt"),
		"/v2/repositories/rate_org/app": readFile(t, "testdata/repo2.txt"),
		"/v2/repositories/team/app.one": readFile(t, "testdata/repo3.txt"),
	}
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) {
		data, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}, "org/app", "rate_org/app", "team/app.one")
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	updated := time.Date(2019, 3, 28, 21, 26, 5, 527650000, time.UTC)
	earliest := time.Since(updated) / time.Second
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	latest := time.Since(updated) / time.Second
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	reader := c.MetricStore().Read()
	check := func(metric string, labels metrix.Labels, want float64) {
		t.Helper()
		got, ok := reader.Value(metric, labels)
		require.True(t, ok, "%s %v", metric, labels)
		assert.Equal(t, want, got, "%s %v", metric, labels)
	}
	check("pull_sum", nil, 55620576)
	charts := createdCharts(plan)
	require.NotEmpty(t, charts[""])
	require.NotEmpty(t, charts["org/app"])
	for repo, pulls := range map[string]float64{"org/app": 18540191, "rate_org/app": 18540192, "team/app.one": 18540193} {
		labels := metrix.Labels{"repository": repo}
		check("pull_count", labels, pulls)
		check("star_count", labels, 45)
		check("status", labels, 1)
		age, ok := reader.Value("last_updated", labels)
		require.True(t, ok)
		assert.GreaterOrEqual(t, age, float64(earliest))
		assert.LessOrEqual(t, age, float64(latest))
		assert.ElementsMatch(t, charts["org/app"], charts[repo])
	}
}

func createdCharts(plan chartengine.Plan) map[string][]string {
	byRepo := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			repo := a.Labels["repository"]
			byRepo[repo] = append(byRepo[repo], a.Meta.Context)
		}
	}
	return byRepo
}

func TestCollector_RepositoryLifecycle(t *testing.T) {
	var missing atomic.Bool
	missing.Store(true)
	data := readFile(t, "testdata/repo1.txt")
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/repositories/org/b" && missing.Load() {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}, "org/a", "org/b")
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan {
		t.Helper()
		return collecttest.CollectPlan(t, c, engine)
	}
	partial := poll()
	first := createdCharts(partial)
	require.NotEmpty(t, first["org/a"])
	assert.NotContains(t, first, "org/b")
	assert.NotContains(t, first, "")
	missing.Store(false)
	full := poll()
	added := createdCharts(full)
	assert.ElementsMatch(t, first["org/a"], added["org/b"])
	require.NotEmpty(t, added[""])
	assert.NotContains(t, added, "org/a")

	// Keep the new repository and the summary through an outage longer than store retention.
	healthy := updatedCharts(t, partial)
	all := updatedCharts(t, full)
	require.NotEmpty(t, healthy)
	require.Greater(t, len(all), len(healthy))
	missing.Store(true)
	for range 12 {
		plan := poll()
		assert.Empty(t, createdCharts(plan))
		assert.ElementsMatch(t, healthy, updatedCharts(t, plan))
	}
	missing.Store(false)
	recovered := poll()
	assert.Empty(t, createdCharts(recovered))
	assert.ElementsMatch(t, all, updatedCharts(t, recovered))
}

// A chart with no observed series can have no update action at all.
func updatedCharts(t *testing.T, plan chartengine.Plan) []string {
	t.Helper()
	var ids []string
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
			t.Fatalf("unexpected removal: %v", a)
		case chartengine.UpdateChartAction:
			for _, value := range a.Values {
				if !value.IsEmpty {
					ids = append(ids, a.ChartID)
				}
			}
		}
	}
	return ids
}

func TestCollector_MissingMeasurements(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want map[string]float64
	}{
		"missing pull count": {
			body: `{"last_updated":"2025-01-02T03:04:05Z","star_count":0,"status":null}`,
			want: map[string]float64{`star_count{repository="org/app"}`: 0},
		},
		"null pull count": {
			body: `{"last_updated":"2025-01-02T03:04:05Z","pull_count":null,"status":1}`,
			want: map[string]float64{`status{repository="org/app"}`: 1},
		},
		"zero pull count": {
			body: `{"last_updated":"2025-01-02T03:04:05Z","pull_count":0,"star_count":null,"status":0}`,
			want: map[string]float64{
				`pull_count{repository="org/app"}`: 0,
				`status{repository="org/app"}`:     0,
				"pull_sum":                         0,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			}, "org/app")
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			delete(got, `last_updated{repository="org/app"}`)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCollector_FailedCycle(t *testing.T) {
	for name, tc := range map[string]struct {
		status  int
		body    string
		wantErr string
	}{
		"unknown repository": {
			status:  http.StatusNotFound,
			body:    `{"message":"object not found","errinfo":{}}`,
			wantErr: "returned HTTP status code: 404 (object not found)",
		},
		"rate limit": {
			status:  http.StatusTooManyRequests,
			body:    `{"detail": "Rate limit exceeded", "error": false}`,
			wantErr: "returned HTTP status code: 429 (Rate limit exceeded)",
		},
		"error without a message": {
			status:  http.StatusNotFound,
			body:    "not found",
			wantErr: "returned HTTP status code: 404",
		},
		"invalid JSON": {
			status:  http.StatusOK,
			body:    "bad response",
			wantErr: "error on parsing response",
		},
		"invalid timestamp": {
			status:  http.StatusOK,
			body:    `{"last_updated":"invalid"}`,
			wantErr: "parsing time",
		},
		"missing timestamp": {
			status:  http.StatusOK,
			body:    `{"pull_count":42}`,
			wantErr: "returned no 'last_updated' field",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}, "org/app")
			for _, err := range []error{c.Check(t.Context()), failedCycle(t, c, t.Context())} {
				require.Error(t, err)
				assert.ErrorContains(t, err, `fetch repository "org/app"`)
				assert.ErrorContains(t, err, tc.wantErr)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledDuringCollection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	data := readFile(t, "testdata/repo1.txt")
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/repositories/org/b" {
			cancel()
			return
		}
		_, _ = w.Write(data)
	}, "org/a", "org/b")
	require.ErrorIs(t, failedCycle(t, c, ctx), context.Canceled)
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
}

func failedCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	return c.Collect(ctx)
}
