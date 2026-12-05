// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"encoding/json"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The generic plan of the same join on PostgreSQL 17 (GENERIC_PLAN) and 13 (PREPARE + EXPLAIN EXECUTE).
var joinPlanRows = []explain.Row{
	{
		ID:          1,
		Parent:      0,
		Depth:       0,
		Node:        "Limit",
		NodeType:    "Limit",
		StartupCost: 969.83,
		TotalCost:   969.83,
		PlanRows:    "1",
		Width:       43,
		Output:      "c.region, (count(*)), (sum(o.total))",
	},
	{
		ID:           2,
		Parent:       1,
		Depth:        1,
		Node:         "->  Sort",
		NodeType:     "Sort",
		Relationship: "Outer",
		StartupCost:  969.83,
		TotalCost:    969.84,
		PlanRows:     "2",
		Width:        43,
		Details:      "Sort Key: (count(*)) DESC",
		Output:       "c.region, (count(*)), (sum(o.total))",
	},
	{
		ID:           3,
		Parent:       2,
		Depth:        2,
		Node:         "      ->  HashAggregate",
		NodeType:     "Aggregate",
		Relationship: "Outer",
		StartupCost:  969.8,
		TotalCost:    969.82,
		PlanRows:     "2",
		Width:        43,
		Details:      "Group Key: c.region; Planned Partitions: 0",
		Output:       "c.region, count(*), sum(o.total)",
	},
	{
		ID:           4,
		Parent:       3,
		Depth:        3,
		Node:         "            ->  Hash Join",
		NodeType:     "Hash Join",
		Relationship: "Outer",
		StartupCost:  267.38,
		TotalCost:    907.3,
		PlanRows:     "8333",
		Width:        7,
		Conditions:   "Hash Cond: (o.customer_id = c.id)",
		Details:      "Inner Unique: true",
		Output:       "c.region, o.total",
	},
	{
		ID:           5,
		Parent:       4,
		Depth:        4,
		Node:         "                  ->  Bitmap Heap Scan on app.orders o",
		NodeType:     "Bitmap Heap Scan",
		Relationship: "Outer",
		Relation:     "app.orders",
		StartupCost:  211.38,
		TotalCost:    829.38,
		PlanRows:     "8333",
		Width:        8,
		Conditions:   "Filter: (o.status = $1); Recheck Cond: (o.customer_id > $2)",
		Output:       "o.id, o.customer_id, o.status, o.total, o.created",
	},
	{
		ID:           6,
		Parent:       5,
		Depth:        5,
		Node:         "                        ->  Bitmap Index Scan on orders_customer_idx",
		NodeType:     "Bitmap Index Scan",
		Relationship: "Outer",
		Index:        "orders_customer_idx",
		StartupCost:  0,
		TotalCost:    209.29,
		PlanRows:     "16667",
		Width:        0,
		Conditions:   "Index Cond: (o.customer_id > $2)",
	},
	{
		ID:           7,
		Parent:       4,
		Depth:        4,
		Node:         "                  ->  Hash",
		NodeType:     "Hash",
		Relationship: "Inner",
		StartupCost:  31,
		TotalCost:    31,
		PlanRows:     "2000",
		Width:        7,
		Output:       "c.region, c.id",
	},
	{
		ID:           8,
		Parent:       7,
		Depth:        5,
		Node:         "                        ->  Seq Scan on app.customers c",
		NodeType:     "Seq Scan",
		Relationship: "Outer",
		Relation:     "app.customers",
		StartupCost:  0,
		TotalCost:    31,
		PlanRows:     "2000",
		Width:        7,
		Output:       "c.region, c.id",
	},
}

func TestPlanRows_JoinFixtures(t *testing.T) {
	columns := []string{
		"rowId", "node", "nodeType", "relation", "index", "startupCost", "totalCost", "rows", "width",
		"conditions", "details", "output", "depth", "parent", "relationship",
	}
	for fixture, version := range map[string]string{
		"pg17_generic_join.json": "170002",
		"pg13_prepare_join.json": "130016",
	} {
		t.Run(fixture, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.plan = readPlanFixture(t, fixture)
			pt.conn.version = version
			pt.conn.params = "2"
			pt.expectVersion(version)
			pt.expectStatements(stmtJoin)

			wire := readPlanWire(t, pt.handle(funcapi.RawMethodRequest{}))
			require.Len(t, wire.Columns, len(columns))
			for index, name := range columns {
				require.Contains(t, wire.Columns, name)
				assert.Equal(t, index, wire.Columns[name].Index, "column %s", name)
			}
			require.Len(t, wire.Data, len(joinPlanRows))
			for rowIndex, row := range joinPlanRows {
				var parent any
				if row.Parent != 0 {
					parent = row.Parent
				}
				want := []any{
					row.ID, row.Node, row.NodeType, row.Relation, row.Index, row.StartupCost, row.TotalCost,
					row.PlanRows, row.Width, row.Conditions, row.Details, row.Output, row.Depth, parent, row.Relationship,
				}
				require.Len(t, wire.Data[rowIndex], len(want))
				for colIndex, cell := range want {
					expected, err := json.Marshal(cell)
					require.NoError(t, err)
					assert.Equal(t, string(expected), string(wire.Data[rowIndex][colIndex]),
						"row %d, column %s", row.ID, columns[colIndex])
				}
			}
		})
	}
}

func TestPlanRows_ExactJSONNumbers(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.conn.version = "170002"
	pt.conn.plan = `[{"Plan":{"Node Type":"Result","Plan Rows":9223372036854775808,"Plans":[
		{"Node Type":"Result","Plan Rows":9007199254740993},
		{"Node Type":"Result","Plan Rows":0}
	]}}]`
	pt.expectVersion("170002")
	pt.expectStatements(stmtJoin)

	wire := readPlanWire(t, pt.handle(funcapi.RawMethodRequest{}))
	require.Contains(t, wire.Columns, "rows")
	require.Len(t, wire.Data, 3)
	col := wire.Columns["rows"].Index
	assert.Equal(t, "9223372036854775808", string(wire.Data[0][col]))
	assert.Equal(t, "9007199254740993", string(wire.Data[1][col]))
	assert.Equal(t, "0", string(wire.Data[2][col]))
}

type planWire struct {
	Columns map[string]struct {
		Index int `json:"index"`
	} `json:"columns"`
	Data [][]json.RawMessage `json:"data"`
}

func readPlanWire(t *testing.T, resp *funcapi.FunctionResponse) planWire {
	t.Helper()
	require.Equal(t, 200, resp.Status, resp.Message)
	// The managed Function response marshals these values with encoding/json.
	data, err := json.Marshal(map[string]any{"columns": resp.Columns, "data": resp.Data})
	require.NoError(t, err)
	var wire planWire
	require.NoError(t, json.Unmarshal(data, &wire))
	return wire
}
