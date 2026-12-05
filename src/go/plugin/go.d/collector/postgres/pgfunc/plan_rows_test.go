// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func readPlanFixture(t *testing.T, name string) *Plan {
	t.Helper()
	plan, err := ParseJSON([]byte(readPlanJSON(t, name)))
	require.NoError(t, err)
	return plan
}

// The generic plan of the same join on PostgreSQL 17 (GENERIC_PLAN) and 13 (PREPARE + EXPLAIN EXECUTE).
var joinPlanRows = []Row{
	{
		ID:          1,
		Parent:      0,
		Depth:       0,
		Node:        "Limit",
		NodeType:    "Limit",
		StartupCost: 969.83,
		TotalCost:   969.83,
		Rows:        "1",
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
		Rows:         "2",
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
		Rows:         "2",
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
		Rows:         "8333",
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
		Rows:         "8333",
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
		Rows:         "16667",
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
		Rows:         "2000",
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
		Rows:         "2000",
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
			pt.conn.plan = readPlanJSON(t, fixture)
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
					row.Rows, row.Width, row.Conditions, row.Details, row.Output, row.Depth, parent, row.Relationship,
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

func TestPlanRows_TreeShape(t *testing.T) {
	type shape struct {
		node         string
		relationship string
		conditions   string
		details      string
	}
	tests := map[string]struct {
		fixture string
		want    []shape
	}{
		"partitions and parallel workers": {
			fixture: "pg17_generic_partition_parallel.json",
			want: []shape{
				{node: "Finalize Aggregate"},
				{node: "->  Gather", relationship: "Outer", details: "Single Copy: false; Workers Planned: 2"},
				{node: "      ->  Partial Aggregate", relationship: "Outer"},
				{node: "            ->  Parallel Append", relationship: "Outer", details: "Subplans Removed: 0"},
				{
					node:         "                  ->  Parallel Seq Scan on app.ev1 ev_1",
					relationship: "Member",
					conditions:   "Filter: ((ev_1.ts >= $1) AND (ev_1.v > $2))",
				},
				{
					node:         "                  ->  Parallel Seq Scan on app.ev2 ev_2",
					relationship: "Member",
					conditions:   "Filter: ((ev_2.ts >= $1) AND (ev_2.v > $2))",
				},
			},
		},
		"CTE and init plans": {
			fixture: "pg17_initplan_cte.json",
			want: []shape{
				{node: "Nested Loop Semi Join", details: "Inner Unique: false"},
				{
					node:         "->  HashAggregate",
					relationship: "CTE big",
					details:      "Group Key: orders.customer_id; Planned Partitions: 0",
				},
				{node: "      ->  Seq Scan on app.orders", relationship: "Outer"},
				{node: "->  Aggregate", relationship: "InitPlan 2"},
				{node: "      ->  Seq Scan on app.customers", relationship: "Outer"},
				{
					node:         "->  Hash Join",
					relationship: "Outer",
					conditions:   "Hash Cond: (c.id = big.customer_id)",
					details:      "Inner Unique: true",
				},
				{
					node:         "      ->  Seq Scan on app.customers c",
					relationship: "Outer",
					conditions:   "Filter: (c.region = (InitPlan 2).col1)",
				},
				{node: "      ->  Hash", relationship: "Inner"},
				{
					node:         "            ->  HashAggregate",
					relationship: "Outer",
					details:      "Group Key: big.customer_id; Planned Partitions: 0",
				},
				{
					node:         "                  ->  CTE Scan on big",
					relationship: "Outer",
					conditions:   "Filter: (big.s > $1)",
				},
				{
					node:         "->  Index Scan using orders_customer_idx on app.orders o",
					relationship: "Inner",
					conditions:   "Filter: (o.status = $2); Index Cond: (o.customer_id = c.id)",
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var got []shape
			for _, r := range planRows(readPlanFixture(t, tc.fixture).root) {
				got = append(got, shape{
					node:         r.Node,
					relationship: r.Relationship,
					conditions:   r.Conditions,
					details:      r.Details,
				})
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestNodeLabel(t *testing.T) {
	tests := map[string]struct {
		fields string
		want   string
	}{
		"left hash join": {
			fields: `{"Node Type": "Hash Join", "Join Type": "Left"}`,
			want:   "Hash Left Join",
		},
		"full merge join": {
			fields: `{"Node Type": "Merge Join", "Join Type": "Full"}`,
			want:   "Merge Full Join",
		},
		"inner nested loop": {
			fields: `{"Node Type": "Nested Loop", "Join Type": "Inner"}`,
			want:   "Nested Loop",
		},
		"anti nested loop": {
			fields: `{"Node Type": "Nested Loop", "Join Type": "Anti"}`,
			want:   "Nested Loop Anti Join",
		},
		"sorted aggregate": {
			fields: `{"Node Type": "Aggregate", "Strategy": "Sorted", "Partial Mode": "Simple"}`,
			want:   "GroupAggregate",
		},
		"partial mixed aggregate": {
			fields: `{"Node Type": "Aggregate", "Strategy": "Mixed", "Partial Mode": "Partial"}`,
			want:   "Partial MixedAggregate",
		},
		"hashed set operation": {
			fields: `{"Node Type": "SetOp", "Strategy": "Hashed", "Command": "Except"}`,
			want:   "HashSetOp Except",
		},
		"sorted set operation": {
			fields: `{"Node Type": "SetOp", "Strategy": "Sorted", "Command": "Intersect All"}`,
			want:   "SetOp Intersect All",
		},
		"foreign select": {
			fields: `{"Node Type": "Foreign Scan", "Operation": "Select", "Async Capable": true, "Relation Name": "remote", "Schema": "fdw", "Alias": "r"}`,
			want:   "Async Foreign Scan on fdw.remote r",
		},
		"foreign update": {
			fields: `{"Node Type": "Foreign Scan", "Operation": "Update", "Relation Name": "remote", "Schema": "fdw", "Alias": "remote"}`,
			want:   "Foreign Update on fdw.remote",
		},
		"custom scan": {
			fields: `{"Node Type": "Custom Scan", "Custom Plan Provider": "ColumnarScan", "Relation Name": "events", "Schema": "public", "Alias": "e"}`,
			want:   "Custom Scan (ColumnarScan) on public.events e",
		},
		"backward index only scan": {
			fields: `{"Node Type": "Index Only Scan", "Parallel Aware": true, "Scan Direction": "Backward", "Index Name": "Orders_PK", "Relation Name": "Orders", "Schema": "app", "Alias": "Orders"}`,
			want:   `Parallel Index Only Scan Backward using "Orders_PK" on app."Orders"`,
		},
		"subquery scan": {
			fields: `{"Node Type": "Subquery Scan", "Alias": "sub"}`,
			want:   "Subquery Scan on sub",
		},
		"values scan": {
			fields: `{"Node Type": "Values Scan", "Alias": "*VALUES*"}`,
			want:   `Values Scan on "*VALUES*"`,
		},
		"function scan": {
			fields: `{"Node Type": "Function Scan", "Function Name": "generate_series", "Schema": "pg_catalog", "Alias": "g"}`,
			want:   "Function Scan on pg_catalog.generate_series g",
		},
		"unknown node type": {
			fields: `{"Node Type": "Future Scan", "Relation Name": "t", "Alias": "t"}`,
			want:   "Future Scan on t",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			plan, err := ParseJSON([]byte(`[{"Plan":` + tc.fields + `}]`))
			require.NoError(t, err)
			assert.Equal(t, tc.want, nodeLabel(plan.root))
		})
	}
}

func TestPlanSemanticLabels(t *testing.T) {
	tests := map[string]struct {
		fields string
		text   string
		want   planLabel
	}{
		"implicit alias of qualified object": {
			fields: `{"Node Type":"Seq Scan","Schema":"app","Relation Name":"orders","Alias":"orders"}`,
			text:   "Seq Scan on app.orders",
			want:   planLabel{name: "Seq Scan", object: "app.orders", alias: "orders"},
		},
		"dotted name in one component": {
			fields: `{"Node Type":"Seq Scan","Relation Name":"app.orders","Alias":"app.orders"}`,
			text:   `Seq Scan on "app.orders"`,
			want:   planLabel{name: "Seq Scan", object: `"app.orders"`, alias: "app.orders"},
		},
		"quoted explicit alias and index": {
			fields: `{"Node Type":"Index Scan","Parallel Aware":true,"Async Capable":true,"Scan Direction":"Backward",
			           "Index Name":"idx on t","Schema":"schema.name","Relation Name":"dotted.name","Alias":"a \"b\""}`,
			text: `Parallel Async Index Scan Backward using "idx on t" on "schema.name"."dotted.name" "a ""b"""`,
			want: planLabel{name: "Parallel Async Index Scan Backward", object: `"schema.name"."dotted.name"`, index: `"idx on t"`, alias: `a "b"`},
		},
		"alias-only scan": {
			fields: `{"Node Type":"Subquery Scan","Alias":"a b"}`,
			text:   `Subquery Scan on "a b"`,
			want:   planLabel{name: "Subquery Scan", alias: "a b"},
		},
		"bitmap index carries no source alias": {
			fields: `{"Node Type":"Bitmap Index Scan","Index Name":"idx.t"}`,
			text:   `Bitmap Index Scan on "idx.t"`,
			want:   planLabel{name: "Bitmap Index Scan", index: `"idx.t"`},
		},
		"join type": {
			fields: `{"Node Type":"Hash Join","Join Type":"Left","Parallel Aware":true}`,
			text:   "Parallel Hash Left Join",
			want:   planLabel{name: "Parallel Hash Left Join"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			jsonPlan, err := ParseJSON([]byte(`[{"Plan":` + tc.fields + `}]`))
			require.NoError(t, err)
			jsonRows := planRows(jsonPlan.root)
			require.Len(t, jsonRows, 1)
			assert.Equal(t, tc.want, jsonRows[0].label)
			assert.Equal(t, tc.text, jsonRows[0].Node)

			text := "  ->  " + tc.text + "  (cost=0.00..0.00 rows=0 width=0)"
			assert.Equal(t, tc.want, parsePlanLabel(text))
			textRows := ParseText("Append\n" + text)
			require.Len(t, textRows, 2)
			assert.Equal(t, tc.want, textRows[1].label)
			assert.Equal(t, text, textRows[1].Node)
		})
	}
}

func TestParseExplainJSON_Invalid(t *testing.T) {
	tests := map[string]string{
		"empty":            ``,
		"not an array":     `{"Plan": {"Node Type": "Result"}}`,
		"extra document":   `[{"Plan":{}}] []`,
		"non-object child": `[{"Plan":{"Plans":[false]}}]`,
		"empty array":      `[]`,
		"no plan":          `[{"Settings": {}}]`,
		"truncated":        `[{"Plan": {"Node Type": "Result", "Plans": [`,
		"plans not array":  `[{"Plan": {"Node Type": "Result", "Plans": {}}}]`,
	}

	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ParseJSON([]byte(input))
			assert.Error(t, err)
		})
	}
}
