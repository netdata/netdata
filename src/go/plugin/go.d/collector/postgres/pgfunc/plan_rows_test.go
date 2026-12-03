// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func readPlanFixture(t *testing.T, name string) *explainPlan {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "query_plan", name))
	require.NoError(t, err)
	plan, err := parseExplainJSON(data)
	require.NoError(t, err)
	return plan
}

// The generic plan of the same join on PostgreSQL 17 (GENERIC_PLAN) and 13 (PREPARE + EXPLAIN EXECUTE).
var joinPlanRows = []planRow{
	{
		id:          1,
		parent:      0,
		depth:       0,
		node:        "Limit",
		nodeType:    "Limit",
		startupCost: 969.83,
		totalCost:   969.83,
		selfCost:    0,
		selfCostPct: 0,
		rows:        "1",
		width:       43,
		output:      "c.region, (count(*)), (sum(o.total))",
	},
	{
		id:           2,
		parent:       1,
		depth:        1,
		node:         "->  Sort",
		nodeType:     "Sort",
		relationship: "Outer",
		startupCost:  969.83,
		totalCost:    969.84,
		selfCost:     0.02,
		selfCostPct:  0,
		rows:         "2",
		width:        43,
		details:      "Sort Key: (count(*)) DESC",
		output:       "c.region, (count(*)), (sum(o.total))",
	},
	{
		id:           3,
		parent:       2,
		depth:        2,
		node:         "      ->  HashAggregate",
		nodeType:     "Aggregate",
		relationship: "Outer",
		startupCost:  969.8,
		totalCost:    969.82,
		selfCost:     62.52,
		selfCostPct:  6.45,
		rows:         "2",
		width:        43,
		details:      "Group Key: c.region; Planned Partitions: 0",
		output:       "c.region, count(*), sum(o.total)",
	},
	{
		id:           4,
		parent:       3,
		depth:        3,
		node:         "            ->  Hash Join",
		nodeType:     "Hash Join",
		relationship: "Outer",
		startupCost:  267.38,
		totalCost:    907.3,
		selfCost:     46.92,
		selfCostPct:  4.84,
		rows:         "8333",
		width:        7,
		conditions:   "Hash Cond: (o.customer_id = c.id)",
		details:      "Inner Unique: true",
		output:       "c.region, o.total",
	},
	{
		id:           5,
		parent:       4,
		depth:        4,
		node:         "                  ->  Bitmap Heap Scan on app.orders o",
		nodeType:     "Bitmap Heap Scan",
		relationship: "Outer",
		relation:     "app.orders",
		startupCost:  211.38,
		totalCost:    829.38,
		selfCost:     620.09,
		selfCostPct:  63.94,
		rows:         "8333",
		width:        8,
		conditions:   "Recheck Cond: (o.customer_id > $2); Filter: (o.status = $1)",
		output:       "o.id, o.customer_id, o.status, o.total, o.created",
	},
	{
		id:           6,
		parent:       5,
		depth:        5,
		node:         "                        ->  Bitmap Index Scan on orders_customer_idx",
		nodeType:     "Bitmap Index Scan",
		relationship: "Outer",
		index:        "orders_customer_idx",
		startupCost:  0,
		totalCost:    209.29,
		selfCost:     209.29,
		selfCostPct:  21.58,
		rows:         "16667",
		width:        0,
		conditions:   "Index Cond: (o.customer_id > $2)",
	},
	{
		id:           7,
		parent:       4,
		depth:        4,
		node:         "                  ->  Hash",
		nodeType:     "Hash",
		relationship: "Inner",
		startupCost:  31,
		totalCost:    31,
		selfCost:     0,
		selfCostPct:  0,
		rows:         "2000",
		width:        7,
		output:       "c.region, c.id",
	},
	{
		id:           8,
		parent:       7,
		depth:        5,
		node:         "                        ->  Seq Scan on app.customers c",
		nodeType:     "Seq Scan",
		relationship: "Outer",
		relation:     "app.customers",
		startupCost:  0,
		totalCost:    31,
		selfCost:     31,
		selfCostPct:  3.2,
		rows:         "2000",
		width:        7,
		output:       "c.region, c.id",
	},
}

func TestParseExplainJSON(t *testing.T) {
	tests := map[string]struct {
		fixture        string
		wantSettings   []planField
		wantQueryID    string
		wantModifyNode bool
		wantRows       []planRow
	}{
		"generic plan, PostgreSQL 17": {
			fixture:      "pg17_generic_join.json",
			wantSettings: nil,
			wantQueryID:  "7530248968882035221",
			wantRows:     joinPlanRows,
		},
		"prepared generic plan, PostgreSQL 13": {
			fixture:      "pg13_prepare_join.json",
			wantSettings: []planField{{key: "plan_cache_mode", value: "force_generic_plan"}},
			wantRows:     joinPlanRows,
		},
		"data-modifying plan": {
			fixture:        "pg17_update.json",
			wantModifyNode: true,
			wantRows: []planRow{
				{
					id:          1,
					node:        "Update on orders",
					nodeType:    "ModifyTable",
					relation:    "orders",
					startupCost: 0.29,
					totalCost:   8.31,
					selfCost:    0,
					selfCostPct: 0,
					rows:        "0",
					width:       0,
				},
				{
					id:           2,
					parent:       1,
					depth:        1,
					node:         "->  Index Scan using orders_pkey on orders",
					nodeType:     "Index Scan",
					relationship: "Outer",
					relation:     "orders",
					index:        "orders_pkey",
					startupCost:  0.29,
					totalCost:    8.31,
					selfCost:     8.31,
					selfCostPct:  100,
					rows:         "1",
					width:        38,
					conditions:   "Index Cond: (id = 1)",
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			plan := readPlanFixture(t, tc.fixture)

			assert.Equal(t, tc.wantSettings, plan.settings)
			assert.Equal(t, tc.wantQueryID, plan.queryID)
			assert.Equal(t, tc.wantModifyNode, plan.root.containsNodeType("ModifyTable"))
			assert.Equal(t, tc.wantRows, planRows(plan.root))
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

	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 200, resp.Status, resp.Message)
	require.NoError(t, pt.mock.ExpectationsWereMet())

	// The managed Function response puts these values in a JSON object and marshals it with encoding/json.
	data, err := json.Marshal(map[string]any{"columns": resp.Columns, "data": resp.Data})
	require.NoError(t, err)
	var wire struct {
		Columns map[string]struct {
			Index int `json:"index"`
		} `json:"columns"`
		Data [][]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(data, &wire))
	require.Contains(t, wire.Columns, "rows")
	require.Len(t, wire.Data, 3)
	col := wire.Columns["rows"].Index
	assert.Equal(t, "9223372036854775808", string(wire.Data[0][col]))
	assert.Equal(t, "9007199254740993", string(wire.Data[1][col]))
	assert.Equal(t, "0", string(wire.Data[2][col]))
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
				{node: "->  Gather", relationship: "Outer", details: "Workers Planned: 2; Single Copy: false"},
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
					conditions:   "Index Cond: (o.customer_id = c.id); Filter: (o.status = $2)",
				},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var got []shape
			for _, r := range planRows(readPlanFixture(t, tc.fixture).root) {
				got = append(got, shape{
					node:         r.node,
					relationship: r.relationship,
					conditions:   r.conditions,
					details:      r.details,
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
			node, err := decodePlanNode(newPlanDecoder(tc.fields))
			require.NoError(t, err)
			assert.Equal(t, tc.want, nodeLabel(node))
		})
	}
}

func TestParseExplainJSON_Invalid(t *testing.T) {
	tests := map[string]string{
		"empty":           ``,
		"not an array":    `{"Plan": {"Node Type": "Result"}}`,
		"empty array":     `[]`,
		"no plan":         `[{"Settings": {}}]`,
		"truncated":       `[{"Plan": {"Node Type": "Result", "Plans": [`,
		"plans not array": `[{"Plan": {"Node Type": "Result", "Plans": {}}}]`,
	}

	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := parseExplainJSON([]byte(input))
			assert.Error(t, err)
		})
	}
}

func newPlanDecoder(s string) *json.Decoder {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	return dec
}
