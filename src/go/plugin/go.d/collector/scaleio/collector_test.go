// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	"net/http"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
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
	tests := map[string]struct {
		prepare    func(*Config)
		wantErr    string
		wantPublic bool
	}{
		"default URL with credentials": {
			prepare: func(*Config) {},
		},
		"no URL": {
			prepare:    func(cfg *Config) { cfg.URL = "" },
			wantErr:    "'url' not set",
			wantPublic: true,
		},
		"URL that cannot be parsed": {
			prepare:    func(cfg *Config) { cfg.URL = "https://jdoe:x9%k4@127.0.0.1" },
			wantErr:    "the URL cannot be parsed",
			wantPublic: true,
		},
		"URL with a repeated scheme": {
			prepare:    func(cfg *Config) { cfg.URL = "http://https//jdoe:x9k4@127.0.0.1" },
			wantErr:    "the URL must start with 'http://' or 'https://', written once",
			wantPublic: true,
		},
		"no username": {
			prepare:    func(cfg *Config) { cfg.Username = "" },
			wantErr:    "'username' and 'password' are required",
			wantPublic: true,
		},
		"no password": {
			prepare:    func(cfg *Config) { cfg.Password = "" },
			wantErr:    "'username' and 'password' are required",
			wantPublic: true,
		},
		"missing CA file": {
			prepare: func(cfg *Config) { cfg.TLSCA = "testdata/missing" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Username = "user"
			c.Password = "password"
			test.prepare(&c.Config)
			defer c.Cleanup(t.Context())

			err := c.Init(t.Context())

			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, test.wantErr)
			for _, secret := range []string{"jdoe", "x9", "k4"} {
				assert.NotContains(t, err.Error(), secret)
			}
			_, public := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		failedPath string
		wantErr    string
	}{
		"success":           {},
		"login fails":       {failedPath: pathLogin, wantErr: "log in: "},
		"discovery fails":   {failedPath: pathInstances, wantErr: "discover instances: "},
		"statistics failed": {failedPath: pathStatistics, wantErr: "query statistics: "},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			gateway := newFakeGateway(t)
			if test.failedPath != "" {
				gateway.failures[test.failedPath] = http.StatusServiceUnavailable
			}
			c := newTestCollector(t, gateway)
			systemCharts := c.ChartTemplateSet()

			err := c.Check(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, err, "503")
			} else {
				require.NoError(t, err)
			}
			assert.Same(t, systemCharts, c.ChartTemplateSet(), "Check adds no charts")

			c.Cleanup(t.Context())
			assert.False(t, c.client.LoggedIn())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	gateway := newFakeGateway(t)
	c := newTestCollector(t, gateway)
	require.NoError(t, c.Check(t.Context()))

	newPoller(t, c)()

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assertSystemReadings(t, c, map[string]float64{
		"capacity_total":          643819520,
		"capacity_unused":         528578560,
		"primary_bandwidth_read":  800,
		"primary_bandwidth_total": 238682400,
		"primary_iops_total":      311400,
		"primary_io_size_total":   770971,
		"num_of_mapped_volumes":   3,
	})
}

func TestCollector_CollectRebalanceAndRebuild(t *testing.T) {
	gateway := newFakeGateway(t)
	system := &gateway.statistics.System
	system.RebalanceReadBwc = client.Bwc{
		NumSeconds:      4,
		TotalWeightInKb: 9,
	}
	system.RebalanceWriteBwc = client.Bwc{
		NumSeconds:      2,
		TotalWeightInKb: 3,
	}
	system.PendingRebalanceCapacityInKb = 30
	system.FwdRebuildReadBwc = client.Bwc{
		NumSeconds:      2,
		TotalWeightInKb: 3,
	}
	system.NormRebuildReadBwc = client.Bwc{
		NumSeconds:      1,
		TotalWeightInKb: 2,
	}
	system.BckRebuildWriteBwc = client.Bwc{
		NumSeconds:      2,
		TotalWeightInKb: 1,
	}
	system.PendingFwdRebuildCapacityInKb = 10
	system.PendingBckRebuildCapacityInKb = 5
	system.PendingNormRebuildCapacityInKb = 3
	c := newTestCollector(t, gateway)

	newPoller(t, c)()

	assertSystemReadings(t, c, map[string]float64{
		"rebalance_bandwidth_read":    2250,
		"rebalance_bandwidth_write":   1500,
		"rebalance_time_until_finish": 8,
		"rebuild_bandwidth_read":      3500,
		"rebuild_bandwidth_write":     500,
		"rebuild_pending_capacity":    18,
	})
}

func TestCollector_CollectRetriesFailedRequest(t *testing.T) {
	for name, path := range map[string]string{
		"discovery":  pathInstances,
		"statistics": pathStatistics,
	} {
		t.Run(name, func(t *testing.T) {
			gateway := newFakeGateway(t)
			c := newTestCollector(t, gateway)
			require.NoError(t, c.Check(t.Context()))
			poll := newPoller(t, c)
			for c.polls%discoveryEvery != discoveryEvery-1 {
				poll()
			}

			// The next poll includes a discovery.
			gateway.failures[path] = http.StatusBadGateway
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, "502")

			delete(gateway.failures, path)
			before := gateway.requests[path]
			poll()
			assert.Equal(t, before+1, gateway.requests[path])
		})
	}
}

func TestCollector_CollectCanceled(t *testing.T) {
	c := newTestCollector(t, newFakeGateway(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func assertSystemReadings(t *testing.T, c *Collector, want map[string]float64) {
	t.Helper()
	reader := c.MetricStore().Read(metrix.ReadFlatten())
	for field, value := range want {
		got, ok := reader.Value("system_"+field, metrix.Labels{
			"measure_field": field,
		})
		require.True(t, ok, field)
		assert.InDelta(t, value, got, 1, field)
	}
}
