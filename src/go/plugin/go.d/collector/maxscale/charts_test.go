// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_EmptyThreads(t *testing.T) {
	c, respond := newTestCollector(t)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Start with an empty list, then outlast both the default chart expiry and store retention.
	respond("/maxscale/threads", `{"data":[]}`)
	var gaps []string
	for i := range 12 {
		var empty []string
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction:
				t.Fatalf("unexpected removal of %s", a.ChartID)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						empty = append(empty, a.ChartID+"."+v.Name)
					}
				}
			}
		}
		if i == 0 {
			require.NotEmpty(t, empty)
			gaps = empty
		}
		assert.ElementsMatch(t, gaps, empty)
	}

	respond("/maxscale/threads", string(readFile(t, "testdata/v24.02.3/maxscale_threads.json")))
	var recovered []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			t.Fatalf("unexpected creation of %s", a.ChartID)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				assert.False(t, v.IsEmpty)
				recovered = append(recovered, a.ChartID+"."+v.Name)
			}
		}
	}
	assert.Subset(t, recovered, gaps)
}

func TestCollector_ServerLifecycle(t *testing.T) {
	const (
		db = `{"id":"db","attributes":{"state":"Master, Running","statistics":{"connections":5},
              "parameters":{"address":"::1","port":3306}}}`
		replica = `{"id":"db_ro","attributes":{"state":"Slave, Running","statistics":{"connections":2},
              "parameters":{"address":"db.local","port":3307}}}`
		both = `{"data":[` + db + `,` + replica + `,{"id":""}]}`
	)
	c, respond := newTestCollector(t)
	respond("/servers", both)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// Identify each server's charts by their labels, independently of chart ID spelling.
	ids := make(map[string][]string)
	contexts := make(map[string][]string)
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && len(a.Labels) > 0 {
			id := a.Labels["server"]
			ids[id] = append(ids[id], a.ChartID)
			contexts[id] = append(contexts[id], a.Meta.Context)
			assert.Equal(t, map[string]string{"db": "[::1]:3306", "db_ro": "db.local:3307"}[id], a.Labels["address"])
		}
	}
	require.NotEmpty(t, ids["db"])
	require.Len(t, ids, 2)
	require.ElementsMatch(t, contexts["db"], contexts["db_ro"])

	respond("/servers", "invalid")
	collectFailure(t, c, t.Context())
	old, ok := c.MetricStore().
		Read(metrix.ReadRaw()).
		Value("server_connections", metrix.Labels{"server": "db", "address": "[::1]:3306"})
	require.True(t, ok)
	assert.Equal(t, 5.0, old)

	// A successful absence of db must not remove db_ro, even though its name starts with db_.
	respond("/servers", `{"data":[`+replica+`]}`)
	var removed []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			removed = append(removed, a.ChartID)
		}
	}
	assert.ElementsMatch(t, ids["db"], removed)
	for range 12 {
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			assert.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}

	respond("/servers", both)
	var created []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			created = append(created, a.ChartID)
		}
	}
	assert.ElementsMatch(t, ids["db"], created)
}

func TestCollector_ServerAddressChange(t *testing.T) {
	c, respond := newTestCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	var ids []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["server"] == "kek" {
			ids = append(ids, a.ChartID)
		}
	}
	require.NotEmpty(t, ids)
	respond("/servers", `{"data":[{"id":"kek","attributes":{"parameters":{"address":"::1","port":3307}}}]}`)
	var updated []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		switch a := action.(type) {
		case chartengine.UpdateChartLabelsAction:
			updated = append(updated, a.ChartID)
			assert.Equal(t, map[string]string{"server": "kek", "address": "[::1]:3307"}, a.Labels)
		case chartengine.CreateChartAction, chartengine.RemoveChartAction:
			t.Fatal("changing the address must preserve server charts")
		}
	}
	assert.ElementsMatch(t, ids, updated)
}

func TestCollector_ServerChartCollision(t *testing.T) {
	for name, test := range map[string]struct {
		first, second string
	}{
		"dot and underscore":           {first: "db.one", second: "db_one"},
		"backslash and underscore":     {first: `db\a`, second: "db_a"},
		"apostrophe and no apostrophe": {first: "db'a", second: "dba"},
	} {
		t.Run(name, func(t *testing.T) {
			checkServerChartOwner(t, test.first, test.second)
		})
	}
}

func checkServerChartOwner(t *testing.T, firstID, secondID string) {
	t.Helper()
	const row = `{"id":%q,"attributes":{"statistics":{"connections":%d}}}`
	first := fmt.Sprintf(row, firstID, 5)
	second := fmt.Sprintf(row, secondID, 2)
	c, respond := newTestCollector(t)
	respond("/servers", `{"data":[`+first+`,`+second+`]}`)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	labels := make(map[string]string)
	for _, test := range []struct {
		rows, owner string
		connections int64
	}{
		{second + "," + first, firstID, 5},
		{second, secondID, 2},
		{first + "," + second, secondID, 2},
	} {
		respond("/servers", fmt.Sprintf(`{"data":[%s]}`, test.rows))
		var total int64
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				labels[a.ChartID] = a.Labels["server"]
			case chartengine.UpdateChartLabelsAction:
				labels[a.ChartID] = a.Labels["server"]
			case chartengine.UpdateChartAction:
				if id := labels[a.ChartID]; id != "" {
					assert.Equal(t, test.owner, id)
					for _, v := range a.Values {
						total += v.Int64
					}
				}
			}
		}
		// Neither server reports an active state, so only its connection count is nonzero.
		assert.Equal(t, test.connections, total)
	}
}
