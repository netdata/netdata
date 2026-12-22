// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"context"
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
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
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
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	creator, ok := collectorapi.DefaultRegistry.Lookup("couchbase")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	assert.Nil(t, creator.Create)
	c := creator.CreateV2()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.MetricStore())
	assert.Implements(t, (*collectorapi.StaticChartTemplateProvider)(nil), c)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())

	for name, url := range map[string]string{
		"unset URL":   "",
		"invalid URL": "127.0.0.1:9090",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = url
			assert.Error(t, c.Init(t.Context()))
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

func TestCollector_Collect(t *testing.T) {
	c, _ := newTestCollector(t, readFile(t, "testdata/6.6.0/buckets_basic_stats.json"))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	got := make(map[string]map[string]float64)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
			name, ok := labels.Get("bucket")
			require.True(t, ok)
			if got[name] == nil {
				got[name] = make(map[string]float64)
			}
			got[name][metric] = value
		})
	assert.Equal(t, map[string]map[string]float64{
		"beer-sample": {
			"bucket_quota_percent_used":         float64(32.70613861083984) * 1000,
			"bucket_ops_per_sec":                1100,
			"bucket_disk_fetches":               1,
			"bucket_item_count":                 7303,
			"bucket_disk_used":                  27690472,
			"bucket_data_used":                  13990431,
			"bucket_mem_used":                   34294872,
			"bucket_vb_active_num_non_resident": 1,
		},
		"gamesim-sample": {
			"bucket_quota_percent_used":         float64(28.21607208251953) * 1000,
			"bucket_ops_per_sec":                1100,
			"bucket_disk_fetches":               1,
			"bucket_item_count":                 586,
			"bucket_disk_used":                  13821793,
			"bucket_data_used":                  5371804,
			"bucket_mem_used":                   29586696,
			"bucket_vb_active_num_non_resident": 1,
		},
		"travel-sample": {
			"bucket_quota_percent_used":         float64(51.80185699462891) * 1000,
			"bucket_ops_per_sec":                1100,
			"bucket_disk_fetches":               1,
			"bucket_item_count":                 31591,
			"bucket_disk_used":                  62244260,
			"bucket_data_used":                  53865472,
			"bucket_mem_used":                   54318184,
			"bucket_vb_active_num_non_resident": 1,
		},
	}, got)
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		body        string
		status      int
		closeServer bool
		cancel      bool
	}{
		"invalid JSON":       {body: `[{"name":"first"},`},
		"empty list":         {body: "[]"},
		"missing name":       {body: `[{"basicStats":{"itemCount":1}}]`},
		"HTTP error":         {status: http.StatusNotFound},
		"connection refused": {closeServer: true},
		"canceled request":   {cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			if tc.closeServer {
				srv.Close()
			}
			c := New()
			c.URL = srv.URL
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			require.Error(t, c.Check(ctx))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			err := collectCycle(ctx, c)
			require.Error(t, err)
			if tc.cancel {
				assert.ErrorIs(t, err, context.Canceled)
			}
			meta := c.MetricStore().Read().CollectMeta()
			assert.EqualValues(t, 1, meta.LastAttemptSeq)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_BucketDimensions(t *testing.T) {
	const (
		both = `[{"name":"app.one","basicStats":{"itemCount":2}},{"name":"app_one","basicStats":{"itemCount":3}}]`
		one  = `[{"name":"app_one","basicStats":{"itemCount":0}}]`
	)
	c, setResponse := newTestCollector(t, []byte(both))
	engine := collecttest.NewChartEngine(t, c)

	plan := collecttest.CollectPlan(t, c, engine)
	var charts []string
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			assert.Empty(t, create.Labels)
			charts = append(charts, create.ChartID)
		}
	}
	require.Len(t, charts, len(bucketFields))
	checkUpdates := func(plan chartengine.Plan, wantGaps map[string]bool) {
		t.Helper()
		var updated []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction, chartengine.UpdateChartLabelsAction:
				t.Fatalf("unexpected bucket lifecycle action: %+v", a)
			case chartengine.UpdateChartAction:
				updated = append(updated, a.ChartID)
				got := make(map[string]bool)
				for _, v := range a.Values {
					got[v.Name] = v.IsEmpty
				}
				assert.Equal(t, wantGaps, got, a.ChartID)
			}
		}
		assert.ElementsMatch(t, charts, updated)
	}
	// Bucket names that differ only in punctuation stay separate dimensions.
	checkUpdates(plan, map[string]bool{"app.one": false, "app_one": false})

	// A bucket missing from a poll keeps its dimension, with a gap.
	setResponse([]byte(one))
	checkUpdates(collecttest.CollectPlan(t, c, engine), map[string]bool{"app.one": true, "app_one": false})
}

func collectCycle(ctx context.Context, c *Collector) error {
	managed, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func newTestCollector(t *testing.T, body []byte) (*Collector, func([]byte)) {
	t.Helper()
	var response atomic.Pointer[[]byte]
	response.Store(&body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/pools/default/buckets?skipMap=true", r.URL.RequestURI())
		_, _ = w.Write(*response.Load())
	}))
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c, func(data []byte) { response.Store(&data) }
}
