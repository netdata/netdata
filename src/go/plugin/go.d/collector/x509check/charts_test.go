// SPDX-License-Identifier: GPL-3.0-or-later

package x509check

import (
	"bytes"
	"context"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	metrixselector "github.com/netdata/netdata/go/plugins/pkg/metrix/selector"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartContract(t *testing.T) {
	c := New()
	c.Source = "https://example.org:443"
	c.CheckFullChain, c.CheckRevocation = true, true
	c.provider = &mockProvider{
		certs: []*x509.Certificate{
			{Subject: pkix.Name{
				CommonName: "example.org",
			}, NotAfter: time.Now().Add(time.Hour)},
			{Subject: pkix.Name{
				CommonName: "issuer",
			}, NotAfter: time.Now().Add(24 * time.Hour)},
		},
	}
	c.revocationStatus = func(context.Context, *x509.Certificate, []*x509.Certificate, time.Time) (bool, error) {
		return true, nil
	}
	require.NoError(t, collectCycle(t, c))
	plan := preparePlan(t, newEngine(t, c), c)

	// Every chart carries the labels of the certificate at its depth.
	certLabels := map[string]map[string]string{
		"0": {"source": c.Source, "common_name": "example.org", "depth": "0"},
		"1": {"source": c.Source, "common_name": "issuer", "depth": "1"},
	}
	depths := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			assert.Equal(t, certLabels[a.Labels["depth"]], a.Labels, a.ChartID)
			depths[a.Labels["depth"]] = true
		}
	}
	assert.Equal(t, map[string]bool{"0": true, "1": true}, depths)

	// Expiry is whole seconds and the state sets are 0 or 1: no instrument is float.
	reader := c.MetricStore().Read(metrix.ReadFlatten())
	floats := make(map[string]bool)
	reader.ForEachSeries(func(name string, _ metrix.LabelView, _ float64) {
		meta, ok := reader.MetricMeta(name)
		require.True(t, ok, name)
		floats[name] = meta.Float
	})
	assert.Equal(t, map[string]bool{
		"expiry":                  false,
		"revocation_status":       false,
		"revocation_check_status": false,
	}, floats)

	creator := collectorapi.DefaultRegistry["x509check"]
	require.NotNil(t, creator.CreateV2)
	assert.Nil(t, creator.Create)
	assert.Equal(t, 60, creator.UpdateEvery)
	require.True(t, creator.StoreFirst)
	var output bytes.Buffer
	require.NoError(t, chartemit.ApplyPlan(netdataapi.New(&output), plan, chartemit.EmitEnv{
		TypeID:      "x509check_test",
		UpdateEvery: 60,
		Plugin:      "go.d",
		Module:      "x509check",
		StoreFirst:  creator.StoreFirst,
		CollectedAt: netdataapi.NewSampleTime(time.Now()),
	}))
	assert.Contains(t, output.String(), "store_first")
}

func TestCollector_ChartLifecycle(t *testing.T) {
	c := New()
	c.Source = "https://example.org:443"
	c.CheckFullChain, c.CheckRevocation = true, true
	provider := &mockProvider{
		certs: []*x509.Certificate{
			{Subject: pkix.Name{
				CommonName: "shared",
			}, NotAfter: time.Now().Add(time.Hour)},
			{Subject: pkix.Name{
				CommonName: "shared",
			}, NotAfter: time.Now().Add(24 * time.Hour)},
		},
	}
	c.provider = provider
	determined := true
	c.revocationStatus = func(context.Context, *x509.Certificate, []*x509.Certificate, time.Time) (bool, error) {
		if !determined {
			return false, failCheck(checkRequestFailed, errors.New("undetermined"))
		}
		return false, nil
	}
	engine := newEngine(t, c)
	require.NoError(t, collectCycle(t, c))
	initial := preparePlan(t, engine, c)
	expiryContext := contextOf(t, c, "expiry")
	contexts := make(map[string]string)
	expiryDepths := make(map[string]bool)
	for _, a := range initial.Actions {
		if create, ok := a.(chartengine.CreateChartAction); ok {
			contexts[create.ChartID] = create.Meta.Context
			if create.Meta.Context == expiryContext {
				expiryDepths[create.Labels["depth"]] = true
			}
		}
	}
	assert.Equal(t, map[string]bool{"0": true, "1": true}, expiryDepths,
		"identical common names must not merge distinct depths")

	// Successful observations with a shorter, renewed chain and unavailable revocation must retain charts with gaps.
	chain := provider.certs
	renewed := *chain[0]
	renewed.Subject.CommonName = "renewed"
	provider.certs = []*x509.Certificate{&renewed}
	determined = false
	// The revocation status of the server certificate is a gap; the check status says why.
	wantUpdated := []string{expiryContext, contextOf(t, c, "revocation_check_status")}
	var renewedCharts map[string]bool
	for cycle := 0; cycle < 20; cycle++ {
		require.NoError(t, collectCycle(t, c))
		plan := preparePlan(t, engine, c)
		var updated []string
		updatedIDs := make(map[string]bool)
		relabeled := make(map[string]bool)
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction, chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected chart lifecycle action at missing cycle %d: %#v", cycle, a)
			case chartengine.UpdateChartLabelsAction:
				relabeled[a.ChartID] = true
				assert.Equal(t, "renewed", a.Labels["common_name"])
			case chartengine.UpdateChartAction:
				updated = append(updated, contexts[a.ChartID])
				updatedIDs[a.ChartID] = true
			}
		}
		assert.ElementsMatch(t, wantUpdated, updated)
		if cycle == 0 {
			assert.Equal(t, updatedIDs, relabeled, "renewal updates metadata without changing identity")
			renewedCharts = relabeled
		}
	}
	provider.certs, determined = chain, true
	require.NoError(t, collectCycle(t, c))
	updated := make(map[string]bool)
	relabeled := make(map[string]bool)
	for _, action := range preparePlan(t, engine, c).Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction, chartengine.RemoveChartAction:
			t.Fatalf("recovery must reuse existing charts: %#v", a)
		case chartengine.UpdateChartLabelsAction:
			relabeled[a.ChartID] = true
			assert.Equal(t, "shared", a.Labels["common_name"])
		case chartengine.UpdateChartAction:
			updated[a.ChartID] = true
		}
	}
	assert.Len(t, updated, len(contexts), "every chart is updated again")
	assert.Equal(t, renewedCharts, relabeled,
		"the restored chain updates the renewed charts' metadata back")
}

// contextOf returns the context of the chart whose dimension selects metric in the live template.
func contextOf(t *testing.T, c *Collector, metric string) string {
	t.Helper()
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	var found []string
	for chartContext, chart := range charts {
		if slices.ContainsFunc(chart.Dimensions, func(dim charttpl.Dimension) bool {
			return selectsMetric(t, dim.Selector, metric)
		}) {
			found = append(found, chartContext)
		}
	}
	require.Len(t, found, 1, "charts selecting %s", metric)
	return found[0]
}

func selectsMetric(t *testing.T, selector, metric string) bool {
	t.Helper()
	compiled, err := metrixselector.ParseCompiled(selector)
	require.NoErrorf(t, err, "selector %q", selector)
	return slices.Contains(compiled.Meta().MetricNames, metric)
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func preparePlan(t *testing.T, engine *chartengine.Engine, c *Collector) chartengine.Plan {
	t.Helper()
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
