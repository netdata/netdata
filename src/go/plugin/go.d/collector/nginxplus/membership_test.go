// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestAbortRecoveryAndThirdMiss(t *testing.T) {
	const path = "/api/8/http/upstreams"
	c, api := newTestCollector(t)
	api.set("/api/8", "[\"connections\",\"http\"]")
	api.set("/api/8/http", "[\"upstreams\"]")
	upstreams := string(readFile(t, "testdata/api-8/http_upstreams.json"))
	require.NoError(t, c.Check(t.Context()))
	st, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cy := st.CycleController()
	abort := func() {
		cy.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		cy.AbortCycle()
	}
	e := collecttest.NewChartEngine(t, c)
	poll := func() serverCharts { return newServerCharts(collecttest.CollectPlan(t, c, e)) }
	keys := poll().created
	require.NotEmpty(t, keys)
	api.set(path, "{}")
	require.Equal(t, serverCharts{gaps: keys}, poll())
	api.set(path, upstreams)
	abort()
	api.set(path, "{}")
	require.Equal(t, serverCharts{gaps: keys}, poll())
	abort()
	require.Equal(t, serverCharts{removed: keys}, poll())
	require.Equal(t, serverCharts{}, poll())
	api.set(path, upstreams)
	require.Equal(t, serverCharts{created: keys, values: keys}, poll())
}

func TestUpstreamFailureAfterCheck(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", `["connections","http"]`)
	api.set("/api/8/http", `["upstreams"]`)
	require.NoError(t, c.Check(t.Context()))
	e := collecttest.NewChartEngine(t, c)
	api.set("/api/8/http/upstreams", "invalid")
	first := collecttest.CollectPlan(t, c, e)
	got := newServerCharts(first)
	all := got.created
	require.NotEmpty(t, all)
	require.Equal(t, serverCharts{created: all, gaps: all}, got)
	incremental := 0
	for _, action := range first.Actions {
		d, ok := action.(chartengine.CreateDimensionAction)
		if ok && strings.Contains(d.ChartID, "http_upstream_server_") && d.Algorithm == chartengine.AlgorithmIncremental {
			incremental++
		}
	}
	require.Positive(t, incremental)
	api.set("/api/8/connections", "invalid")
	require.Error(t, failedCycle(t.Context(), t, c))
	api.set("/api/8/connections", `{"accepted":20}`)
	require.Equal(t, serverCharts{gaps: all}, newServerCharts(collecttest.CollectPlan(t, c, e)))
	require.Equal(t, serverCharts{removed: all}, newServerCharts(collecttest.CollectPlan(t, c, e)))
}

func TestChecksDoNotCountAsMissingPolls(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", "[\"connections\",\"http\"]")
	api.set("/api/8/http", "[\"upstreams\"]")
	initial := c.MetricStore().Read().CollectMeta()
	require.NoError(t, c.Check(t.Context()))
	api.set("/api/8/http/upstreams", "{}")
	for range 4 {
		require.NoError(t, c.Check(t.Context()))
	}
	require.Equal(t, initial, c.MetricStore().Read().CollectMeta())
	e := collecttest.NewChartEngine(t, c)
	first := newServerCharts(collecttest.CollectPlan(t, c, e))
	require.NotEmpty(t, first.created)
	require.Equal(t, first.created, first.gaps)
	require.Equal(t, serverCharts{gaps: first.created}, newServerCharts(collecttest.CollectPlan(t, c, e)))
	require.Equal(t, serverCharts{removed: first.created}, newServerCharts(collecttest.CollectPlan(t, c, e)))
}

func TestCheckDoesNotResetMisses(t *testing.T) {
	c, api := newTestCollector(t)
	api.set("/api/8", `["connections","http"]`)
	api.set("/api/8/http", `["upstreams"]`)
	require.NoError(t, c.Check(t.Context()))
	e := collecttest.NewChartEngine(t, c)
	poll := func() serverCharts { return newServerCharts(collecttest.CollectPlan(t, c, e)) }
	first := poll()
	require.Len(t, first.created, 16)
	api.set("/api/8/http/upstreams", "{}")
	for range 2 {
		require.Equal(t, serverCharts{gaps: first.created}, poll())
	}
	before := c.MetricStore().Read().CollectMeta()
	api.set("/api/8/http/upstreams", string(readFile(t, "testdata/api-8/http_upstreams.json")))
	require.NoError(t, c.Check(t.Context()))
	require.Equal(t, before, c.MetricStore().Read().CollectMeta())
	api.set("/api/8/http/upstreams", "{}")
	third := poll()
	require.Equal(t, serverCharts{removed: first.created}, third)
}
