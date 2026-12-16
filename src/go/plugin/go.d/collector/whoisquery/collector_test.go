// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_ChartTemplate(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/whoisquery.conf")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	// The alert converts seconds to days, so its display unit differs from the chart's.
	// The integrations tests check its expressions against the documented dimension and template variables.
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.ErrorContains(t, c.Init(t.Context()), "source is not set")
	c.Cleanup(t.Context())

	c.Source = "example.org"
	require.NoError(t, c.Init(t.Context()))
	assert.IsType(t, &whoisClient{}, c.prov)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	c := New()
	c.Source = "example.org"
	require.NoError(t, c.Init(t.Context()))

	probeErr := errors.New("WHOIS failed")
	c.prov = mockProvider{err: probeErr}
	require.ErrorIs(t, c.Check(t.Context()), probeErr)

	c.prov = mockProvider{seconds: 12345.678}
	require.NoError(t, c.Check(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		seconds float64
		want    float64
	}{
		"registered": {seconds: 12345.678, want: 12345},
		"at expiry":  {seconds: 0, want: 0},
		"expired":    {seconds: -42.75, want: -42},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Source = "Example.ORG."
			require.NoError(t, c.Init(t.Context()))
			c.prov = mockProvider{seconds: test.seconds}

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{
				`expiry{domain="Example.ORG."}`:                         test.want,
				`days_until_expiration_warning{domain="Example.ORG."}`:  30,
				`days_until_expiration_critical{domain="Example.ORG."}`: 15,
			}, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_AlertInputs(t *testing.T) {
	creator := collectorapi.DefaultRegistry["whoisquery"]
	require.NotNil(t, creator.CreateV2)
	assert.True(t, creator.StoreFirst)
	assert.Equal(t, 60, creator.UpdateEvery)
	c := creator.CreateV2().(*Collector)
	c.Source = "example.org"
	c.DaysUntilWarn, c.DaysUntilCrit = 45, 7
	require.NoError(t, c.Init(t.Context()))
	c.prov = mockProvider{seconds: 12345}
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
	require.NoError(t, err)
	variables := make(map[string]float64)
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Equal(t, map[string]string{"domain": c.Source}, a.Labels)
		case chartengine.UpdateChartAction:
			for _, v := range a.Variables {
				variables[v.Name] = v.Value
			}
		}
	}
	require.NoError(t, attempt.Commit())
	assert.Equal(t, map[string]float64{
		"days_until_expiration_warning":  float64(c.DaysUntilWarn),
		"days_until_expiration_critical": float64(c.DaysUntilCrit),
	}, variables)
}

func TestCollector_CollectFailureAndRecovery(t *testing.T) {
	c := New()
	c.Source = "example.org"
	require.NoError(t, c.Init(t.Context()))
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := store.CycleController()
	c.prov = mockProvider{seconds: 123}
	cc.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cc.CommitCycleSuccess())

	queryErr := errors.New("WHOIS failed")
	c.prov = mockProvider{err: queryErr}
	cc.BeginCycle()
	err := c.Collect(t.Context())
	require.ErrorIs(t, err, queryErr)
	assert.ErrorContains(t, err, c.Source)
	cc.AbortCycle()

	labels := metrix.Labels{"domain": c.Source}
	_, fresh := store.Read().Value("expiry", labels)
	assert.False(t, fresh)
	value, ok := store.Read(metrix.ReadRaw()).Value("expiry", labels)
	require.True(t, ok)
	assert.Equal(t, 123.0, value)

	c.prov = mockProvider{seconds: 60}
	cc.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cc.CommitCycleSuccess())
	value, ok = store.Read().Value("expiry", labels)
	require.True(t, ok)
	assert.Equal(t, 60.0, value)
}

type mockProvider struct {
	seconds float64
	err     error
}

func (m mockProvider) remainingTime() (float64, error) {
	return m.seconds, m.err
}
