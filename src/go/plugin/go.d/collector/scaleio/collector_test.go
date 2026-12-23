// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataSelectedStatistics, _ = os.ReadFile("testdata/selected_statistics.json")
	dataInstances, _          = os.ReadFile("testdata/instances.json")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":         dataConfigJSON,
		"dataConfigYAML":         dataConfigYAML,
		"dataSelectedStatistics": dataSelectedStatistics,
		"dataInstances":          dataInstances,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		user, password, ca string
		wantErr            bool
	}{
		"valid":            {user: "user", password: "pass"},
		"missing username": {password: "pass", wantErr: true},
		"missing password": {user: "user", wantErr: true},
		"missing CA":       {user: "user", password: "pass", ca: "testdata/missing", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Username, c.Password, c.TLSCA = tc.user, tc.password, tc.ca
			err := c.Init(t.Context())
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_InitFailsOnInvalidURL(t *testing.T) {
	tests := map[string]struct {
		url     string
		wantErr string
	}{
		"cannot be parsed": {
			url:     "https://jdoe:x9%k4@127.0.0.1",
			wantErr: "parse 'url': the URL cannot be parsed",
		},
		// Joining an API path removes the double slash that shows the mistake, so it must be found before that.
		"repeated scheme without a colon": {
			url:     "http://https//jdoe:x9k4@127.0.0.1",
			wantErr: "parse 'url': the URL must start with 'http://' or 'https://', written once",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.URL = test.url
			collr.Username = "admin"
			collr.Password = "password"

			err := collr.Init(t.Context())

			require.ErrorContains(t, err, test.wantErr)
			for _, part := range []string{"jdoe", "x9", "k4"} {
				assert.NotContains(t, err.Error(), part)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, path := range map[string]string{
		"success":            "",
		"login failure":      "/api/login",
		"discovery failure":  "/api/instances",
		"statistics failure": "/api/instances/querySelectedStatistics",
	} {
		t.Run(name, func(t *testing.T) {
			gateway := fixtureGateway(t)
			c := newTestCollector(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				gateway.ServeHTTP(w, r)
			}))
			err := c.Check(t.Context())
			if path != "" {
				require.ErrorContains(t, err, "503")
			} else {
				require.NoError(t, err)
				assert.True(t, c.client.LoggedIn())
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			c.Cleanup(t.Context())
			assert.False(t, c.client.LoggedIn())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	gateway := fixtureGateway(t)
	gateway.Instances.StoragePoolList[0].CapacityAlertHighThreshold = 70
	c := newTestCollector(t, gateway)
	require.NoError(t, c.Check(t.Context()))
	plan := newPoller(t, c)()
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	reader := c.MetricStore().Read(metrix.ReadFlatten())
	for field, want := range map[string]int64{
		"capacity_total":          643819520,
		"capacity_unused":         528578560,
		"primary_bandwidth_read":  800,
		"primary_bandwidth_total": 238682400,
		"primary_iops_total":      311400,
		"primary_io_size_total":   770971,
		"num_of_mapped_volumes":   3,
	} {
		v, ok := reader.Value("system_"+field, metrix.Labels{
			"measure_field": field,
		})
		require.True(t, ok, field)
		assert.Equal(t, want, int64(v), field)
	}

	// Each threshold comes from its own pool's discovery response.
	want := make(map[string]float64)
	for _, pool := range gateway.Instances.StoragePoolList {
		prefix := "storage_pool_" + pool.ID + "_capacity_alert_"
		want[prefix+"high_threshold"] = float64(pool.CapacityAlertHighThreshold)
		want[prefix+"critical_threshold"] = float64(pool.CapacityAlertCriticalThreshold)
	}
	assert.Equal(t, want, chartVariables(plan))
}

func TestCollector_RebalanceAndRebuild(t *testing.T) {
	gateway := fixtureGateway(t)
	s := &gateway.Statistics.System
	s.RebalanceReadBwc = client.Bwc{
		NumSeconds:      4,
		TotalWeightInKb: 9,
	}
	s.RebalanceWriteBwc = client.Bwc{
		NumSeconds:      2,
		TotalWeightInKb: 3,
	}
	s.PendingRebalanceCapacityInKb = 30
	s.FwdRebuildReadBwc = client.Bwc{
		NumSeconds:      2,
		TotalWeightInKb: 3,
	}
	s.NormRebuildReadBwc = client.Bwc{
		NumSeconds:      1,
		TotalWeightInKb: 2,
	}
	s.BckRebuildWriteBwc = client.Bwc{
		NumSeconds:      2,
		TotalWeightInKb: 1,
	}
	s.PendingBckRebuildCapacityInKb = 5
	s.PendingNormRebuildCapacityInKb = 3
	s.PendingFwdRebuildCapacityInKb = 10
	c := newTestCollector(t, gateway)
	require.NoError(t, c.Check(t.Context()))
	newPoller(t, c)()
	reader := c.MetricStore().Read(metrix.ReadFlatten())
	for field, want := range map[string]float64{
		"rebalance_bandwidth_read":    2250,
		"rebalance_bandwidth_write":   1500,
		"rebalance_time_until_finish": 8,
		"rebuild_bandwidth_read":      3500,
		"rebuild_bandwidth_write":     500,
		"rebuild_pending_capacity":    18,
	} {
		got, ok := reader.Value("system_"+field, metrix.Labels{
			"measure_field": field,
		})
		require.True(t, ok, field)
		assert.Equal(t, want, got, field)
	}
}

func TestCollector_CollectFailure(t *testing.T) {
	for name, path := range map[string]string{
		"statistics": "/api/instances/querySelectedStatistics",
		"discovery":  "/api/instances",
	} {
		t.Run(name, func(t *testing.T) {
			gateway := fixtureGateway(t)
			var failed atomic.Bool
			var calls atomic.Int32
			c := newTestCollector(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == path {
					calls.Add(1)
					if failed.Load() {
						w.WriteHeader(http.StatusBadGateway)
						return
					}
				}
				gateway.ServeHTTP(w, r)
			}))
			require.NoError(t, c.Check(t.Context()))
			poll := newPoller(t, c)
			for range 3 {
				poll()
			}
			before := c.MetricStore().Read().CollectMeta()
			failed.Store(true)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, "502")
			after := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
			require.Equal(t, before.LastAttemptSeq+1, after.LastAttemptSeq)

			failed.Store(false)
			attempts := calls.Load()
			poll()
			assert.Equal(t, attempts+1, calls.Load(), "retry the failed operation on the next poll")
		})
	}
}

func TestCollector_ConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(fixtureGateway(t))
	t.Cleanup(srv.Close)
	c := testCollectorAt(t, srv.URL)
	require.NoError(t, c.Check(t.Context()))
	srv.Close()
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "query selected statistics")
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_CollectCanceled(t *testing.T) {
	c := newTestCollector(t, fixtureGateway(t))
	require.NoError(t, c.Check(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func fixtureGateway(t *testing.T) *client.MockScaleIOAPIServer {
	t.Helper()
	g := &client.MockScaleIOAPIServer{
		User:     "user",
		Password: "pass",
		Token:    "fixture",
	}
	require.NoError(t, json.Unmarshal(dataSelectedStatistics, &g.Statistics))
	require.NoError(t, json.Unmarshal(dataInstances, &g.Instances))
	return g
}

func newTestCollector(t *testing.T, handler http.Handler) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return testCollectorAt(t, srv.URL)
}

func testCollectorAt(t *testing.T, url string) *Collector {
	t.Helper()
	c := New()
	c.URL = url
	c.Username = "user"
	c.Password = "pass"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
