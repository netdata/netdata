// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readPlanFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "query_plan", name))
	require.NoError(t, err)
	return string(data)
}

// The recorded_pgsm24_* fixtures are pg_stat_monitor 2.4 query_plan values from Percona PostgreSQL 17. The
// recorded_costs and recorded_analyze fixtures are PostgreSQL 17 text EXPLAIN output in the form Aurora captures with
// aurora_stat_plans.with_costs (the default) and with_analyze.
func TestParseTextPlan(t *testing.T) {
	tests := map[string]struct {
		fixture string
		want    []Row
	}{
		"pg_stat_monitor index only scan": {
			fixture: "recorded_pgsm24_index_only.txt",
			want: []Row{
				{ID: 1, Node: "Aggregate", NodeType: "Aggregate"},
				{ID: 2, Parent: 1, Depth: 1, Node: "  ->  Index Only Scan using p3_orders_customer on p3_orders",
					NodeType: "Index Only Scan", Index: "p3_orders_customer", Relation: "p3_orders",
					Conditions: "Index Cond: (customer = 700)"},
			},
		},
		"pg_stat_monitor subplan and initplan": {
			fixture: "recorded_pgsm24_subplan.txt",
			want: []Row{
				{ID: 1, Node: "Limit", NodeType: "Limit"},
				{ID: 2, Parent: 1, Depth: 1, Node: "  ->  Index Scan using p3_orders_pkey on p3_orders o",
					NodeType: "Index Scan", Index: "p3_orders_pkey", Relation: "p3_orders",
					Conditions: "Index Cond: (id < 500); Filter: (status = 'open'::text)"},
				{
					ID:           3,
					Parent:       2,
					Depth:        2,
					Node:         "          ->  Result",
					NodeType:     "Result",
					Relationship: "SubPlan 2",
				},
				{
					ID:           4,
					Parent:       3,
					Depth:        3,
					Node:         "                  ->  Limit",
					NodeType:     "Limit",
					Relationship: "InitPlan 1",
				},
				{ID: 5, Parent: 4, Depth: 4,
					Node:     "                        ->  Index Scan Backward using p3_orders_pkey on p3_orders i",
					NodeType: "Index Scan", Index: "p3_orders_pkey", Relation: "p3_orders",
					Conditions: "Filter: (customer = o.customer)"},
			},
		},
		"pg_stat_monitor CTE, initplan and ordinary children": {
			fixture: "recorded_pgsm24_cte_initplan.txt",
			want: []Row{
				{ID: 1, Node: "HashAggregate", NodeType: "HashAggregate", Details: "Group Key: o.status"},
				{ID: 2, Parent: 1, Depth: 1, Node: "    ->  HashAggregate", NodeType: "HashAggregate",
					Relationship: "CTE c", Details: "Group Key: p3_orders.customer"},
				{ID: 3, Parent: 2, Depth: 2, Node: "          ->  Seq Scan on p3_orders", NodeType: "Seq Scan",
					Relation: "p3_orders"},
				{
					ID:           4,
					Parent:       1,
					Depth:        1,
					Node:         "    ->  Aggregate",
					NodeType:     "Aggregate",
					Relationship: "InitPlan 2",
				},
				{
					ID:         5,
					Parent:     4,
					Depth:      2,
					Node:       "          ->  Seq Scan on p3_orders p3_orders_1",
					NodeType:   "Seq Scan",
					Relation:   "p3_orders",
					Conditions: "Filter: (status = 'open'::text)",
				},
				{ID: 6, Parent: 1, Depth: 1, Node: "  ->  Hash Join", NodeType: "Hash Join",
					Conditions: "Hash Cond: (o.customer = c.customer)"},
				{ID: 7, Parent: 6, Depth: 2, Node: "        ->  Seq Scan on p3_orders o", NodeType: "Seq Scan",
					Relation: "p3_orders", Conditions: "Filter: ((id)::numeric > (InitPlan 2).col1)"},
				{ID: 8, Parent: 6, Depth: 2, Node: "        ->  Hash", NodeType: "Hash"},
				{ID: 9, Parent: 8, Depth: 3, Node: "              ->  CTE Scan on c", NodeType: "CTE Scan"},
			},
		},
		"estimated costs": {
			fixture: "recorded_costs.txt",
			want: []Row{
				{ID: 1, Node: "Update on p3_orders  (cost=0.29..8.47 rows=0 width=0)", NodeType: "Update",
					Relation: "p3_orders", StartupCost: 0.29, TotalCost: 8.47, Rows: "0", Estimated: true},
				{ID: 2, Parent: 1, Depth: 1,
					Node:     "  ->  Index Scan using p3_orders_customer on p3_orders  (cost=0.29..8.47 rows=2 width=38)",
					NodeType: "Index Scan", Index: "p3_orders_customer", Relation: "p3_orders",
					StartupCost: 0.29, TotalCost: 8.47, Rows: "2", Width: 38, Estimated: true,
					Conditions: "Index Cond: (customer = 76)"},
			},
		},
		"measured costs and summary lines": {
			fixture: "recorded_analyze.txt",
			want: []Row{
				{
					ID:          1,
					Node:        "Update on p3_orders  (cost=0.29..8.47 rows=0 width=0) (actual time=0.031..0.031 rows=0 loops=1)",
					NodeType:    "Update",
					Relation:    "p3_orders",
					StartupCost: 0.29,
					TotalCost:   8.47,
					Rows:        "0",
					Estimated:   true,
					Details:     "Actual: time=0.031..0.031 rows=0 loops=1; Planning Time: 0.046 ms; Execution Time: 0.056 ms",
				},
				{ID: 2, Parent: 1, Depth: 1,
					Node:     "  ->  Index Scan using p3_orders_customer on p3_orders  (cost=0.29..8.47 rows=2 width=38) (actual time=0.021..0.021 rows=0 loops=1)",
					NodeType: "Index Scan", Index: "p3_orders_customer", Relation: "p3_orders",
					StartupCost: 0.29, TotalCost: 8.47, Rows: "2", Width: 38, Estimated: true,
					Details: "Actual: time=0.021..0.021 rows=0 loops=1", Conditions: "Index Cond: (customer = 76)"},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assertPlanTableRows(t, tc.want, ParseText(readPlanFixture(t, tc.fixture)))
		})
	}
}

func TestParseTextPlan_CutPlan(t *testing.T) {
	text := readPlanFixture(t, "recorded_pgsm24_cut.txt")
	require.Len(t, text, PgsmPlanTextLimit)

	rows := ParseText(text)

	require.Len(t, rows, 14)
	for i, row := range rows[:11] {
		assert.Equal(t, i, row.Depth, "row %d", row.ID)
	}
	assertPlanTableRows(t, []Row{{
		ID:       14,
		Parent:   8,
		Depth:    8,
		Node:     strings.Repeat(" ", 44) + "->  I",
		NodeType: "I",
	}}, rows[len(rows)-1:])
}

func TestParseTextPlan_Robustness(t *testing.T) {
	tests := map[string]struct {
		text string
		want []Row
	}{
		"empty": {text: "\n  \n", want: nil},
		"windows line ends and unknown lines": {
			text: "Seq Scan on \"Odd \"\"Name\"\".T\" x\r\n  Rows Removed by Filter: 3\r\n  something odd\r\n",
			want: []Row{
				{ID: 1, Node: `Seq Scan on "Odd ""Name"".T" x`, NodeType: "Seq Scan", Relation: `Odd "Name".T`,
					Details: "Rows Removed by Filter: 3; something odd"},
			},
		},
		"arrow outdented below the root": {
			text: "  Limit\n->  Seq Scan on t\n",
			want: []Row{
				{ID: 1, Node: "  Limit", NodeType: "Limit"},
				{ID: 2, Parent: 1, Depth: 1, Node: "->  Seq Scan on t", NodeType: "Seq Scan", Relation: "t"},
			},
		},
		"verbose output and never executed": {
			text: "Seq Scan on public.t  (cost=0.00..1.00 rows=10 width=4) (never executed)\n  Output: id\n",
			want: []Row{{ID: 1, Node: "Seq Scan on public.t  (cost=0.00..1.00 rows=10 width=4) (never executed)",
				NodeType: "Seq Scan", Relation: "public.t", StartupCost: 0, TotalCost: 1, Rows: json.Number("10"), Width: 4,
				Estimated: true, Details: "Actual: never executed", Output: "id"}},
		},
		"suffix markers inside a quoted name": {
			text: "Seq Scan on \"t (actual rows=5 loops=1)\"  (cost=0.00..1.00 rows=10 width=4)\n",
			want: []Row{{ID: 1, Node: `Seq Scan on "t (actual rows=5 loops=1)"  (cost=0.00..1.00 rows=10 width=4)`,
				NodeType: "Seq Scan", Relation: "t (actual rows=5 loops=1)", StartupCost: 0, TotalCost: 1,
				Rows: json.Number("10"), Width: 4, Estimated: true}},
		},
		"measurements without costs": {
			text: "Hash Join (actual time=0.020..0.031 rows=2 loops=1)\n" +
				"  ->  Seq Scan on t (actual rows=5 loops=1)\n" +
				"  ->  Hash (never executed)\n",
			want: []Row{
				{ID: 1, Node: "Hash Join (actual time=0.020..0.031 rows=2 loops=1)", NodeType: "Hash Join",
					Details: "Actual: time=0.020..0.031 rows=2 loops=1"},
				{ID: 2, Parent: 1, Depth: 1, Node: "  ->  Seq Scan on t (actual rows=5 loops=1)", NodeType: "Seq Scan",
					Relation: "t", Details: "Actual: rows=5 loops=1"},
				{ID: 3, Parent: 1, Depth: 1, Node: "  ->  Hash (never executed)", NodeType: "Hash",
					Details: "Actual: never executed"},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assertPlanTableRows(t, tc.want, ParseText(tc.text))
		})
	}
}

func TestParseTextPlan_QuotedNewlines(t *testing.T) {
	tests := map[string]string{
		"literal with doubled quote":           "'it''s quoted\n  ->  Seq Scan on false_node\n  after list'",
		"escaped quote in escape string":       "E'it\\'s quoted\n  ->  Seq Scan on false_node\n  after list'",
		"ordinary literal ending in backslash": "'it''s quoted\n  ->  Seq Scan on false_node\n  after list\\'",
		"identifier with doubled quote":        "\"it\"\"s quoted\n  ->  Seq Scan on false_node\n  after list\"",
	}

	for name, quoted := range tests {
		t.Run(name, func(t *testing.T) {
			filter := "Filter: (" + quoted + " IS NOT NULL)"
			text := "Append\n  " + filter + "\n  ->  Seq Scan on real_node\n"
			rows := ParseText(text)
			require.Len(t, rows, 2)
			assert.Equal(t, filter, rows[0].Conditions)
			assert.Equal(t, "real_node", rows[1].Relation)
		})
	}
}

func TestParseTextPlan_CutQuotedValue(t *testing.T) {
	text := "Append\n  Filter: ('unfinished\n  ->  Seq Scan on false_node"
	rows := ParseText(text)
	require.Len(t, rows, 1)
	assert.Equal(t, "Filter: ('unfinished\n  ->  Seq Scan on false_node", rows[0].Conditions)

	text = "Seq Scan on \"first \"\""
	rows = ParseText(text)
	require.Len(t, rows, 1)
	assert.Equal(t, `first "`, rows[0].Relation)
	assert.Equal(t, `"first """`, rows[0].label.object)
}

func TestParseTextPlan_QuotedProperties(t *testing.T) {
	column := "\"it\"\"s quoted\n  ->  Seq Scan on false_node\n  still quoted\""
	text := "HashAggregate\n  Output: " + column + "\n  Group Key: " + column + "\n  ->  Seq Scan on real_node\n"
	rows := ParseText(text)
	require.Len(t, rows, 2)
	assert.Equal(t, column, rows[0].Output)
	assert.Equal(t, "Group Key: "+column, rows[0].Details)
	assert.Equal(t, "real_node", rows[1].Relation)

	sampling := "Sampling: supplier's_sample ('before\n  ->  Seq Scan on false_node\n  after')"
	text = "Sample Scan on t\n  " + sampling + "\n  ->  Result\n"
	rows = ParseText(text)
	require.Len(t, rows, 2)
	assert.Equal(t, sampling, rows[0].Details)
	assert.Equal(t, "Result", rows[1].NodeType)
}

func TestParseTextPlan_RawDetails(t *testing.T) {
	text := "Insert on supplier\n  Conflict Resolution: NOTHING\n" +
		"  Conflict Arbiter Indexes: supplier's_pkey\n  ->  Result\n"

	rows := ParseText(text)
	require.Len(t, rows, 2)
	assert.Equal(t, "Conflict Resolution: NOTHING; Conflict Arbiter Indexes: supplier's_pkey", rows[0].Details)
	assert.Equal(t, "Result", rows[1].NodeType)
	assert.Equal(t, rows[0].ID, rows[1].Parent)

	text = "Custom Scan (provider\")\n  ->  Seq Scan on t\n"
	rows = ParseText(text)
	require.Len(t, rows, 2)
	assert.Equal(t, `Custom Scan (provider")`, rows[0].Node)
	assert.Equal(t, "t", rows[1].Relation)
}

func TestParseTextPlan_CTERawName(t *testing.T) {
	text := "Result\n  CTE Sales Filter: sales' forecast\n    ->  Seq Scan on t"
	rows := ParseText(text)
	require.Len(t, rows, 2)
	assert.Equal(t, "CTE Sales Filter: sales' forecast", rows[1].Relationship)

	name := "sales\n  ->  Seq Scan on false_node"
	text = "\n  \nCTE Scan on \"" + name + "\"\n"
	rows = ParseText(text)
	require.Len(t, rows, 1)
	assert.Equal(t, name, rows[0].label.alias)
}

func TestParseTextPlan_MultilineCTEHeader(t *testing.T) {
	// PostgreSQL prints the materialized CTE's name raw in the header and quoted in the scan.
	for _, name := range []string{"sales\nforecast", "\nforecast"} {
		text := "Seq Scan on fp_outer\n  Filter: (id > (InitPlan 2).col1)\n  InitPlan 2\n" +
			"    ->  Aggregate\n          CTE " + name + "\n            ->  Seq Scan on fp_inner\n" +
			"                  Filter: (qty > 1)\n          ->  CTE Scan on \"" + name + "\""
		for _, plan := range []string{text, PgsmFingerprintText(text, false)} {
			rows := ParseText(plan)
			require.Len(t, rows, 4)
			assert.Equal(t, rows[1].ID, rows[2].Parent)
			assert.Equal(t, "CTE "+name, rows[2].Relationship)
			assert.Equal(t, rows[1].ID, rows[3].Parent)
			assert.Empty(t, rows[3].Relationship)
			assert.Equal(t, name, rows[3].label.alias)
		}
	}

	// A recorded plan can end in the raw name, before the CTE's first child.
	cut := "Result\n  CTE sales\n->  forecast"
	assert.Len(t, ParseText(cut), 1)
	assert.Equal(t, "Result", PgsmFingerprintText(cut, true))
}

func TestTextPlanTarget(t *testing.T) {
	tests := map[string]struct {
		label                     string
		name, index, relationName string
	}{
		"bitmap index scan": {
			label: "Bitmap Index Scan on orders_pkey",
			name:  "Bitmap Index Scan",
			index: "orders_pkey",
		},
		"bitmap heap scan": {
			label:        "Bitmap Heap Scan on app.orders o",
			name:         "Bitmap Heap Scan",
			relationName: "app.orders",
		},
		"parallel seq scan": {
			label:        "Parallel Seq Scan on orders",
			name:         "Parallel Seq Scan",
			relationName: "orders",
		},
		"function scan": {label: "Function Scan on generate_series g", name: "Function Scan"},
		"foreign scan": {
			label:        "Foreign Scan on remote_orders",
			name:         "Foreign Scan",
			relationName: "remote_orders",
		},
		"join":                 {label: "Nested Loop Left Join", name: "Nested Loop Left Join"},
		"custom scan provider": {label: "Custom Scan (Citus Adaptive)", name: "Custom Scan (Citus Adaptive)"},
		"foreign direct modify": {
			label:        "Foreign Update on public.remote_orders",
			name:         "Foreign Update",
			relationName: "public.remote_orders",
		},
		"quoted names holding the separators": {
			label:        `Index Scan using "idx on x" on "t using y" t`,
			name:         "Index Scan",
			index:        "idx on x",
			relationName: "t using y",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			label, gotIndex, gotRelation := textPlanTarget(tc.label)
			assert.Equal(t, []string{tc.name, tc.index, tc.relationName}, []string{label.name, gotIndex, gotRelation})
		})
	}
}

func assertPlanTableRows(t *testing.T, want, got []Row) {
	t.Helper()
	for i := range got {
		got[i].label = planLabel{}
	}
	assert.Equal(t, want, got)
}
