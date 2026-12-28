// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestAbortNewDatabaseAndOptionalSection(t *testing.T) {
	conn := newMockReplicaSet()
	conn.databases = []string{"admin", "config"}
	conn.editStatus = withoutOptionalSections
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	conn.databases = []string{"newdb"}
	conn.editStatus = nil
	st, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cy := st.CycleController()
	cy.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	cy.AbortCycle()
	conn.editStatus = withoutOptionalSections
	conn.failing["listDatabaseNames"] = true
	require.NoError(t, collectCycle(t.Context(), c))
	require.Empty(t, seriesOf(c, "database", "newdb"))
	for _, key := range []string{"admin", "config"} {
		row := seriesOf(c, "database", key)
		require.Len(t, row, 7)
		for _, v := range row {
			require.True(t, math.IsNaN(v))
		}
	}
	require.NotContains(t, seriesOf(c, "", ""), "network_slow_dns_value")
	require.Empty(t, seriesOf(c, "lock_type", "global"))
	conn.failing["listDatabaseNames"] = false
	conn.editStatus = nil
	require.NoError(t, collectCycle(t.Context(), c))
	require.Contains(t, seriesOf(c, "database", "newdb"), "database_collections")
	require.Empty(t, seriesOf(c, "database", "config"))
	require.Contains(t, seriesOf(c, "", ""), "network_slow_dns_value")
	require.Equal(t, float64(0), seriesOf(c, "", "")["network_slow_dns_value"])
}

func TestPartialDatabaseListingWithAndWithoutCheck(t *testing.T) {
	for scenario, seed := range map[string]bool{"checked": true, "direct": false} {
		t.Run(scenario, func(t *testing.T) {
			conn := newMockStandalone()
			c := newTestCollector(t, conn)
			if seed {
				require.NoError(t, c.Check(t.Context()))
			}
			require.Empty(t, seriesOf(c, "database", "local"))
			e := collecttest.NewChartEngine(t, c)
			conn.databases = []string{"admin", "newdb", "config"}
			conn.failing["dbStats config"] = true
			calls := 0
			conn.onDBStats = func() { calls++ }
			plan := collecttest.CollectPlan(t, c, e)
			require.Equal(t, 3, calls)
			old := createdCharts(plan, "database", "local")
			newOnPartial := createdCharts(plan, "database", "newdb")
			require.Empty(t, newOnPartial)
			require.Empty(t, seriesOf(c, "database", "newdb"))
			if seed {
				require.Len(t, old, 7)
				require.Subset(t, gapCharts(plan), old)
				for _, v := range seriesOf(c, "database", "local") {
					require.True(t, math.IsNaN(v))
				}
				require.Equal(t, float64(3), seriesOf(c, "database", "admin")["database_collections"])
			} else {
				require.Empty(t, old)
				require.Empty(t, seriesOf(c, "database", "admin"))
			}
			conn.failing["dbStats config"] = false
			plan = collecttest.CollectPlan(t, c, e)
			admitted := createdCharts(plan, "database", "newdb")
			require.Len(t, admitted, 7)
			require.ElementsMatch(t, old, removedCharts(plan))
		})
	}
}

func TestFailedCheckDoesNotAdmitServerSections(t *testing.T) {
	conn := newMockReplicaSet()
	c := newTestCollector(t, conn)
	initial := c.MetricStore().Read().CollectMeta()
	conn.failing["listDatabaseNames"] = true
	require.Error(t, c.Check(t.Context()))
	conn.failing["listDatabaseNames"] = false
	conn.editStatus = withoutOptionalSections
	require.NoError(t, c.Check(t.Context()))
	require.Equal(t, initial, c.MetricStore().Read().CollectMeta())
	require.Empty(t, seriesOf(c, "", ""))
	conn.failing["listDatabaseNames"] = true
	require.NoError(t, collectCycle(t.Context(), c))
	require.NotContains(t, seriesOf(c, "", ""), "network_slow_dns_value")
	require.NotEmpty(t, seriesOf(c, "database", "local"))
	conn.failing["listDatabaseNames"] = false
	conn.editStatus = nil
	require.NoError(t, collectCycle(t.Context(), c))
	require.Contains(t, seriesOf(c, "", ""), "network_slow_dns_value")
}
