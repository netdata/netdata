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
	"golang.org/x/sys/unix"
)

func TestConfig(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		[]byte(`{"vnode":"test","update_every":5,"destination":"/mnt/data","mode":"both","request_size":"8KiB"}`),
		[]byte("vnode: test\nupdate_every: 5\ndestination: /mnt/data\nmode: both\nrequest_size: 8KiB\n"))
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml", collecttest.ConfigSchemaCheck{Defaults: true})
	defaults := New().Config
	assert.EqualValues(t, "read", defaults.Mode.Normalized())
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
	for mode, operations := range map[string][]string{
		"": {"read"}, "read": {"read"}, "write": {"write"}, "both": {"read", "write"},
	} {
		t.Run(mode, func(t *testing.T) {
			c := New()
			c.Destination = t.TempDir()
			c.Mode = confopt.Enum[modeSpec](mode)
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(t.Context()) })
			require.NoError(t, c.Check(t.Context()))
			for range 2 {
				mx, err := collecttest.CollectScalarSeries(c, metrix.ReadRaw())
				require.NoError(t, err)
				require.Len(t, mx, len(operations))
				for _, op := range operations {
					key := fmt.Sprintf("%s_latency_seconds{destination=%q,request_size=%q}", op, c.Destination, "4KiB")
					assert.Positive(t, mx[key], key)
				}
			}
			c.Cleanup(t.Context())
			entries, err := os.ReadDir(c.Destination)
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}

func TestBothRequiresDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "existing")
	data := make([]byte, 4096)
	require.NoError(t, os.WriteFile(file, data, 0o600))
	c := New()
	c.Destination = file
	c.Mode = modeBoth
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	require.ErrorContains(t, c.Check(t.Context()), "require a directory")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "require a directory")
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, data, got)
}

func TestBothRecoversFailedReadIndependently(t *testing.T) {
	c := New()
	c.Destination = t.TempDir()
	c.Mode = modeBoth
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	mx, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Len(t, mx, 2)
	// Truncate only the read operation's private file to force a real short read.
	require.NoError(t, unix.Ftruncate(c.operations[0].probe.fd, 0))
	mx, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Len(t, mx, 1)
	assert.Positive(t, mx[fmt.Sprintf("write_latency_seconds{destination=%q,request_size=%q}", c.Destination, "4KiB")])
	mx, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Len(t, mx, 2)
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
	c.Mode = modeBoth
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
	charts := make(map[string]string)
	for _, action := range attempt.Plan().Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			charts[action.ChartID] = action.Meta.Context
			assert.Equal(t, "seconds", action.Meta.Units)
			assert.Equal(t, map[string]string{"destination": c.Destination, "request_size": "4KiB"}, action.Labels)
		case chartengine.CreateDimensionAction:
			assert.Equal(t, "latency", action.Name)
			assert.True(t, action.Float)
			assert.Equal(t, 1, action.Divisor)
		case chartengine.UpdateChartAction:
			require.Len(t, action.Values, 1)
			assert.True(t, action.Values[0].IsFloat)
			assert.Positive(t, action.Values[0].Float64)
		}
	}
	assert.Equal(t, map[string]string{"read_latency": "ioping.read_latency", "write_latency": "ioping.write_latency"}, charts)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestChartsSurviveMissingOperationSamples(t *testing.T) {
	c := New()
	c.Destination = t.TempDir()
	c.Mode = modeBoth
	require.NoError(t, c.Init(t.Context()))
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycles := managed.CycleController()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	for _, phase := range []struct {
		missing string
		count   int
	}{
		{count: 1}, {missing: modeRead, count: 10}, {missing: modeWrite, count: 10}, {count: 1},
	} {
		for range phase.count {
			cycles.BeginCycle()
			var want []string
			for _, op := range c.operations {
				if op.target.operation != phase.missing {
					op.latency.Observe(0.001)
					want = append(want, op.target.operation+"_latency")
				}
			}
			require.NoError(t, cycles.CommitCycleSuccess())
			attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
			require.NoError(t, err)
			var updated []string
			for _, action := range attempt.Plan().Actions {
				switch a := action.(type) {
				case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
					t.Fatalf("missing %q sample retired an active chart or dimension: %v", phase.missing, a)
				case chartengine.UpdateChartAction:
					for _, value := range a.Values {
						if !value.IsEmpty {
							updated = append(updated, a.ChartID)
						}
					}
				}
			}
			require.ElementsMatch(t, want, updated)
			require.NoError(t, attempt.Commit())
		}
	}
}
