// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"context"
	"maps"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, json, yaml)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.ReportsDir = ""
	assert.ErrorContains(t, c.Init(t.Context()), "reports_dir")
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_ChartTemplate(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	c.ReportsDir = "testdata"
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Empty(t, samples(c))

	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, map[string]float64{
		"report_availconn":                  3804,
		"report_availssl":                   3814,
		"report_bps_in":                     0,
		"report_bps_out":                    240,
		"report_plainconn":                  10,
		"report_private_cache_hits_per_sec": 0,
		"report_pub_cache_hits_per_sec":     0,
		"report_req_per_sec":                1560,
		"report_req_processing":             168,
		"report_ssl_bps_in":                 16,
		"report_ssl_bps_out":                3120,
		"report_sslconn":                    186,
		"report_static_hits_per_sec":        760,
	}, samples(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_PartialReports(t *testing.T) {
	c := New()
	c.ReportsDir = t.TempDir()
	writeReport(t, c, ".rtreport", "BPS_IN: 0, BPS_OUT: 1.9\n"+
		"REQ_RATE []: REQ_PER_SEC: 1.239, PUB_CACHE_HITS_PER_SEC: 0.009\n"+
		"REQ_RATE [example]: REQ_PER_SEC: 40\n")
	writeReport(t, c, ".rtreport.2", "BPS_IN: 0, BPS_OUT: 0.9\nPLAINCONN: 5, AVAILCONN: 7\n"+
		"REQ_RATE []: REQ_PER_SEC: 2.349, PUB_CACHE_HITS_PER_SEC: 0.009, PRIVATE_CACHE_HITS_PER_SEC: 1.5\n")
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))

	got := samples(c)
	assert.True(t, math.IsNaN(got["report_static_hits_per_sec"]))
	maps.DeleteFunc(got, func(_ string, value float64) bool { return math.IsNaN(value) })
	assert.Equal(t, map[string]float64{
		"report_bps_in":                     0,
		"report_bps_out":                    8,
		"report_plainconn":                  5,
		"report_availconn":                  7,
		"report_req_per_sec":                357,
		"report_pub_cache_hits_per_sec":     0,
		"report_private_cache_hits_per_sec": 150,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		prepare func(*testing.T, *Collector)
		wantErr string
	}{
		"missing directory": {
			prepare: func(_ *testing.T, c *Collector) { c.ReportsDir = filepath.Join(c.ReportsDir, "missing") },
			wantErr: "no such file",
		},
		"empty directory": {
			wantErr: "no reports found",
		},
		"unreadable report": {
			prepare: func(t *testing.T, c *Collector) {
				require.NoError(t, os.Mkdir(filepath.Join(c.ReportsDir, ".rtreport"), 0700))
			},
			wantErr: "is a directory",
		},
		"no finite reading": {
			prepare: func(t *testing.T, c *Collector) {
				writeReport(t, c, ".rtreport", "BPS_IN: NaN, BPS_OUT: +Inf\n")
			},
			wantErr: "not a litespeed report",
		},
		"only virtual hosts": {
			prepare: func(t *testing.T, c *Collector) {
				writeReport(t, c, ".rtreport", "REQ_RATE [example]: REQ_PER_SEC: 1\n")
			},
			wantErr: "not a litespeed report",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.ReportsDir = t.TempDir()
			if tc.prepare != nil {
				tc.prepare(t, c)
			}
			require.NoError(t, c.Init(t.Context()))
			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			assert.ErrorContains(t, collectCycle(t.Context(), c), tc.wantErr)
			assert.Empty(t, samples(c))
		})
	}
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c := New()
	c.ReportsDir = t.TempDir()
	writeReport(t, c, ".rtreport", "BPS_IN: 2, BPS_OUT: 3\n")
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 24.0, samples(c)["report_bps_out"])
	before := c.MetricStore().Read().CollectMeta()

	writeReport(t, c, ".rtreport", "BPS_IN: 5\n")
	writeReport(t, c, ".rtreport.2", "BPS_IN: broken\n")
	require.ErrorContains(t, collectCycle(t.Context(), c), "not a litespeed report")
	assert.Empty(t, samples(c))
	assert.Equal(t, before.LastSuccessSeq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	writeReport(t, c, ".rtreport.2", "BPS_IN: 4\n")
	require.NoError(t, collectCycle(t.Context(), c))
	got := samples(c)
	assert.Equal(t, 72.0, got["report_bps_in"])
	assert.True(t, math.IsNaN(got["report_bps_out"]))
}

func TestCollector_Cancellation(t *testing.T) {
	c := New()
	c.ReportsDir = "testdata"
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Empty(t, samples(c))
}

func writeReport(t *testing.T, c *Collector, filename, data string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(c.ReportsDir, filename), []byte(data), 0600))
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func samples(c *Collector) map[string]float64 {
	out := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		out[name] = value
	})
	return out
}
