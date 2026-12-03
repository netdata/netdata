// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfig(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		[]byte(`{"vnode":"test","update_every":5,"destination":"/mnt/data","mode":"write","request_size":"8KiB"}`),
		[]byte("vnode: test\nupdate_every: 5\ndestination: /mnt/data\nmode: write\nrequest_size: 8KiB\n"))
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml", collecttest.ConfigSchemaCheck{Defaults: true})
	defaults := New().Config
	assert.Equal(t, "read", defaults.Mode)
	assert.Equal(t, 4*confopt.KiB, defaults.RequestSize)
	assert.Equal(t, 1, defaults.UpdateEvery)
	for name, change := range map[string]func(*Config){
		"missing path":      func(cfg *Config) { cfg.Destination = "" },
		"relative path":     func(cfg *Config) { cfg.Destination = "relative" },
		"unknown mode":      func(cfg *Config) { cfg.Mode = "mixed" },
		"zero size":         func(cfg *Config) { cfg.RequestSize = 0 },
		"excessive size":    func(cfg *Config) { cfg.RequestSize = maxRequestSize + 1 },
		"negative interval": func(cfg *Config) { cfg.UpdateEvery = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Destination = t.TempDir()
			change(&c.Config)
			require.Error(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
		})
	}
}

func TestCollectorLifecycle(t *testing.T) {
	for _, mode := range []string{"read", "write"} {
		t.Run(mode, func(t *testing.T) {
			c := New()
			c.Destination = t.TempDir()
			c.Mode = mode
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(t.Context()) })
			require.NoError(t, c.Check(t.Context()))
			key := fmt.Sprintf("latency_ns{destination=%q,mode=%q,request_size=%q}", c.Destination, mode, "4KiB")
			for range 2 {
				mx, err := collecttest.CollectScalarSeries(c, metrix.ReadRaw())
				require.NoError(t, err)
				require.Len(t, mx, 1)
				require.Contains(t, mx, key)
				assert.Positive(t, mx[key])
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			c.Cleanup(t.Context())
			entries, err := os.ReadDir(c.Destination)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestCollectorRecoversAfterShortRead(t *testing.T) {
	file := filepath.Join(t.TempDir(), "probe.dat")
	data := make([]byte, 4096)
	require.NoError(t, os.WriteFile(file, data, 0o600))
	c := New()
	c.Destination = file
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.NoError(t, os.Truncate(file, 16))
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	require.NoError(t, os.Rename(file, file+".old"))
	require.NoError(t, os.WriteFile(file, data, 0o600))
	mx, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Len(t, mx, 1)
}

func TestChartUsesJobIdentityAndDestinationLabels(t *testing.T) {
	c := New()
	c.Destination = t.TempDir()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	engine, err := chartengine.New(chartengine.WithRuntimeStore(nil))
	require.NoError(t, err)
	template, err := chartengine.NewTemplateSetYAML([]byte(c.ChartTemplateYAML()))
	require.NoError(t, err)
	attempt, err := engine.PreparePlanWithOptions(c.store.Read(metrix.ReadRaw()), chartengine.PlanOptions{TemplateSet: template})
	require.NoError(t, err)
	defer attempt.Abort()
	var charts []chartengine.CreateChartAction
	for _, action := range attempt.Plan().Actions {
		if chart, ok := action.(chartengine.CreateChartAction); ok {
			charts = append(charts, chart)
		}
	}
	require.Len(t, charts, 1)
	assert.Equal(t, "latency", charts[0].ChartID)
	assert.Equal(t, "ioping.latency", charts[0].Meta.Context)
	assert.Equal(t, map[string]string{"destination": c.Destination, "mode": "read", "request_size": "4KiB"}, charts[0].Labels)
}
