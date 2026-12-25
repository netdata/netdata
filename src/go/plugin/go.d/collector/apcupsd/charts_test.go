// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartLifecycle(t *testing.T) {
	full := readFile(t, "testdata/status.txt")
	lost := readFile(t, "testdata/status_commlost.txt")
	client := &fakeClient{
		response: full,
	}
	c := newTestCollector(t, client)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)

	contexts := make(map[string]string) // context by chart ID
	poll := func(response []byte, statusOnly bool) {
		t.Helper()
		client.response = response
		first := len(contexts) == 0
		plan := collecttest.CollectPlan(t, c, engine)
		updated := make(map[string][]string) // dimension names by context
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.True(t, first, "unexpected chart creation after the first poll")
				assert.Empty(t, a.Labels)
				contexts[a.ChartID] = a.Meta.Context
			case chartengine.UpdateChartAction:
				ctx := contexts[a.ChartID]
				for _, v := range a.Values {
					updated[ctx] = append(updated[ctx], v.Name)
					wantGap := statusOnly && !slices.Contains(statusFlags, v.Name)
					assert.Equal(t, wantGap, v.IsEmpty, "%s/%s", ctx, v.Name)
				}
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected removal: %v", a)
			}
		}
		for ctx, chart := range charts {
			names, static, err := collecttest.ChartDimensionNames(chart, nil)
			require.NoError(t, err)
			require.True(t, static)
			assert.ElementsMatch(t, names, updated[ctx], ctx)
		}
	}

	// Every chart has all its dimensions from the first poll, also during a long loss of contact.
	poll(lost, true)
	poll(full, false)
	for range 22 { // beyond chart expiry and the store's series and descriptor retention
		poll(lost, true)
	}
	poll(full, false)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}
