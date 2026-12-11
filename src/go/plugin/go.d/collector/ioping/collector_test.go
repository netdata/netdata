// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v2"
)

func TestConfig(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		[]byte(`{"vnode":"test","update_every":5,"destination":"/mnt/data","mode":"both","request_size":"8KiB"}`),
		[]byte("vnode: test\nupdate_every: 5\ndestination: /mnt/data\nmode: both\nrequest_size: 8KiB\n"))
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(*Config)
		wantErr bool
	}{
		"defaults":                     {change: func(*Config) {}},
		"empty mode means read":        {change: func(cfg *Config) { cfg.Mode = "" }},
		"largest request size":         {change: func(cfg *Config) { cfg.RequestSize = maxRequestSize }},
		"missing destination":          {change: func(cfg *Config) { cfg.Destination = "" }, wantErr: true},
		"relative destination":         {change: func(cfg *Config) { cfg.Destination = "relative" }, wantErr: true},
		"unknown mode":                 {change: func(cfg *Config) { cfg.Mode = "mixed" }, wantErr: true},
		"zero request size":            {change: func(cfg *Config) { cfg.RequestSize = 0 }, wantErr: true},
		"request size above the limit": {change: func(cfg *Config) { cfg.RequestSize = maxRequestSize + 1 }, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Destination = t.TempDir()
			tc.change(&c.Config)
			t.Cleanup(func() { c.Cleanup(t.Context()) })

			err := c.Init(t.Context())

			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Lifecycle(t *testing.T) {
	for mode, operations := range map[string][]operation{
		"":        {opRead},
		modeRead:  {opRead},
		modeWrite: {opWrite},
		modeBoth:  {opRead, opWrite},
	} {
		t.Run("mode "+mode, func(t *testing.T) {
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
					assert.Positive(t, mx[latencySeries(c, op)], op)
				}
			}

			c.Cleanup(t.Context())
			entries, err := os.ReadDir(c.Destination)
			require.NoError(t, err)
			assert.Empty(t, entries, "private probe files must not outlive the job")
		})
	}
}

func TestCollector_HonorsCancellation(t *testing.T) {
	c := New()
	c.Destination = t.TempDir()
	c.Mode = modeBoth
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	for _, p := range c.probes {
		assert.Nil(t, p.handle, "a canceled cycle must not open %s probe", p.spec.op)
	}
}

func TestCollector_BothModeRequiresDirectory(t *testing.T) {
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

func TestCollector_BothModeRecoversFailedReadIndependently(t *testing.T) {
	c := New()
	c.Destination = t.TempDir()
	c.Mode = modeBoth
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	mx, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Len(t, mx, 2)

	// Truncate only the read probe's private file to force a real short read.
	require.Equal(t, opRead, c.probes[0].spec.op)
	require.NoError(t, unix.Ftruncate(c.probes[0].handle.fd, 0))
	mx, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, []string{latencySeries(c, opWrite)}, slices.Collect(maps.Keys(mx)))

	mx, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Len(t, mx, 2)
}

func TestCollector_RecoversAfterShortRead(t *testing.T) {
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

func TestCollector_ChartsPublishFloatSecondsWithDocumentedLabels(t *testing.T) {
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
	attempt, err := engine.PreparePlanWithOptions(
		c.store.Read(metrix.ReadRaw()),
		chartengine.PlanOptions{
			TemplateSet: template,
		},
	)
	require.NoError(t, err)
	defer attempt.Abort()

	wantLabels := map[string]string{"destination": c.Destination, "request_size": c.RequestSize.String()}
	var charts, updates int
	for _, action := range attempt.Plan().Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			charts++
			assert.Equal(t, wantLabels, action.Labels)
		case chartengine.CreateDimensionAction:
			assert.True(t, action.Float, "latency is a fractional number of seconds")
			assert.Equal(t, 1, action.Multiplier)
			assert.Equal(t, 1, action.Divisor)
		case chartengine.UpdateChartAction:
			updates++
			require.Len(t, action.Values, 1)
			assert.True(t, action.Values[0].IsFloat)
			assert.Positive(t, action.Values[0].Float64)
		}
	}
	assert.Equal(t, len(c.probes), charts, "one chart per enabled operation")
	assert.Equal(t, len(c.probes), updates)
	assert.ElementsMatch(t, documentedLabels(t), slices.Collect(maps.Keys(wantLabels)))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_ChartsSurviveMissingOperationSamples(t *testing.T) {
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

	// Distinct values identify each operation's chart in the plan.
	sample := map[operation]float64{opRead: 0.001, opWrite: 0.002}
	for _, phase := range []struct {
		missing operation
		cycles  int
	}{
		{cycles: 1},
		{missing: opRead, cycles: 10},
		{missing: opWrite, cycles: 10},
		{cycles: 1},
	} {
		for range phase.cycles {
			cycles.BeginCycle()
			var want []float64
			for _, p := range c.probes {
				if p.spec.op != phase.missing {
					p.latency.Observe(sample[p.spec.op])
					want = append(want, sample[p.spec.op])
				}
			}
			require.NoError(t, cycles.CommitCycleSuccess())

			attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
			require.NoError(t, err)
			var updated []float64
			for _, action := range attempt.Plan().Actions {
				switch a := action.(type) {
				case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
					t.Fatalf("missing %q sample retired an active chart or dimension: %v", phase.missing, a)
				case chartengine.UpdateChartAction:
					for _, value := range a.Values {
						if !value.IsEmpty {
							updated = append(updated, value.Float64)
						}
					}
				}
			}
			require.ElementsMatch(t, want, updated)
			require.NoError(t, attempt.Commit())
		}
	}
}

func latencySeries(c *Collector, op operation) string {
	return fmt.Sprintf("%s_latency_seconds{destination=%q,request_size=%q}", op, c.Destination, c.RequestSize)
}

func documentedLabels(t *testing.T) []string {
	t.Helper()
	var metadata struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels []struct{ Name string }
				}
			}
		}
	}
	raw, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &metadata))
	require.Len(t, metadata.Modules, 1)
	require.Len(t, metadata.Modules[0].Metrics.Scopes, 1)
	var names []string
	for _, label := range metadata.Modules[0].Metrics.Scopes[0].Labels {
		names = append(names, label.Name)
	}
	return names
}
