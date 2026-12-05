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
)

func readRecordedPlan(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "query_plan", name))
	require.NoError(t, err)
	return string(data)
}

// The recorded_pgsm24_* fixtures are pg_stat_monitor 2.4 query_plan values from Percona PostgreSQL 17. The
// recorded_costs and recorded_analyze fixtures are PostgreSQL 17 text EXPLAIN output in the form Aurora captures with
// aurora_stat_plans.with_costs (the default) and with_analyze.
func TestParseTextPlan(t *testing.T) {
	tests := map[string]struct {
		fixture string
		want    []planRow
	}{
		"pg_stat_monitor index only scan": {
			fixture: "recorded_pgsm24_index_only.txt",
			want: []planRow{
				{id: 1, node: "Aggregate", nodeType: "Aggregate"},
				{id: 2, parent: 1, depth: 1, node: "  ->  Index Only Scan using p3_orders_customer on p3_orders",
					nodeType: "Index Only Scan", index: "p3_orders_customer", relation: "p3_orders",
					conditions: "Index Cond: (customer = 700)"},
			},
		},
		"pg_stat_monitor subplan and initplan": {
			fixture: "recorded_pgsm24_subplan.txt",
			want: []planRow{
				{id: 1, node: "Limit", nodeType: "Limit"},
				{id: 2, parent: 1, depth: 1, node: "  ->  Index Scan using p3_orders_pkey on p3_orders o",
					nodeType: "Index Scan", index: "p3_orders_pkey", relation: "p3_orders",
					conditions: "Index Cond: (id < 500); Filter: (status = 'open'::text)"},
				{
					id:           3,
					parent:       2,
					depth:        2,
					node:         "          ->  Result",
					nodeType:     "Result",
					relationship: "SubPlan 2",
				},
				{
					id:           4,
					parent:       3,
					depth:        3,
					node:         "                  ->  Limit",
					nodeType:     "Limit",
					relationship: "InitPlan 1",
				},
				{id: 5, parent: 4, depth: 4,
					node:     "                        ->  Index Scan Backward using p3_orders_pkey on p3_orders i",
					nodeType: "Index Scan", index: "p3_orders_pkey", relation: "p3_orders",
					conditions: "Filter: (customer = o.customer)"},
			},
		},
		"pg_stat_monitor CTE, initplan and ordinary children": {
			fixture: "recorded_pgsm24_cte_initplan.txt",
			want: []planRow{
				{id: 1, node: "HashAggregate", nodeType: "HashAggregate", details: "Group Key: o.status"},
				{id: 2, parent: 1, depth: 1, node: "    ->  HashAggregate", nodeType: "HashAggregate",
					relationship: "CTE c", details: "Group Key: p3_orders.customer"},
				{id: 3, parent: 2, depth: 2, node: "          ->  Seq Scan on p3_orders", nodeType: "Seq Scan",
					relation: "p3_orders"},
				{
					id:           4,
					parent:       1,
					depth:        1,
					node:         "    ->  Aggregate",
					nodeType:     "Aggregate",
					relationship: "InitPlan 2",
				},
				{
					id:         5,
					parent:     4,
					depth:      2,
					node:       "          ->  Seq Scan on p3_orders p3_orders_1",
					nodeType:   "Seq Scan",
					relation:   "p3_orders",
					conditions: "Filter: (status = 'open'::text)",
				},
				{id: 6, parent: 1, depth: 1, node: "  ->  Hash Join", nodeType: "Hash Join",
					conditions: "Hash Cond: (o.customer = c.customer)"},
				{id: 7, parent: 6, depth: 2, node: "        ->  Seq Scan on p3_orders o", nodeType: "Seq Scan",
					relation: "p3_orders", conditions: "Filter: ((id)::numeric > (InitPlan 2).col1)"},
				{id: 8, parent: 6, depth: 2, node: "        ->  Hash", nodeType: "Hash"},
				{id: 9, parent: 8, depth: 3, node: "              ->  CTE Scan on c", nodeType: "CTE Scan"},
			},
		},
		"estimated costs": {
			fixture: "recorded_costs.txt",
			want: []planRow{
				{id: 1, node: "Update on p3_orders  (cost=0.29..8.47 rows=0 width=0)", nodeType: "Update",
					relation: "p3_orders", startupCost: 0.29, totalCost: 8.47, rows: "0", estimated: true},
				{id: 2, parent: 1, depth: 1,
					node:     "  ->  Index Scan using p3_orders_customer on p3_orders  (cost=0.29..8.47 rows=2 width=38)",
					nodeType: "Index Scan", index: "p3_orders_customer", relation: "p3_orders",
					startupCost: 0.29, totalCost: 8.47, rows: "2", width: 38, estimated: true,
					conditions: "Index Cond: (customer = 76)"},
			},
		},
		"measured costs and summary lines": {
			fixture: "recorded_analyze.txt",
			want: []planRow{
				{
					id:          1,
					node:        "Update on p3_orders  (cost=0.29..8.47 rows=0 width=0) (actual time=0.031..0.031 rows=0 loops=1)",
					nodeType:    "Update",
					relation:    "p3_orders",
					startupCost: 0.29,
					totalCost:   8.47,
					rows:        "0",
					estimated:   true,
					details:     "Actual: time=0.031..0.031 rows=0 loops=1; Planning Time: 0.046 ms; Execution Time: 0.056 ms",
				},
				{id: 2, parent: 1, depth: 1,
					node:     "  ->  Index Scan using p3_orders_customer on p3_orders  (cost=0.29..8.47 rows=2 width=38) (actual time=0.021..0.021 rows=0 loops=1)",
					nodeType: "Index Scan", index: "p3_orders_customer", relation: "p3_orders",
					startupCost: 0.29, totalCost: 8.47, rows: "2", width: 38, estimated: true,
					details: "Actual: time=0.021..0.021 rows=0 loops=1", conditions: "Index Cond: (customer = 76)"},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assertPlanTableRows(t, tc.want, parseTextPlan(readRecordedPlan(t, tc.fixture)))
		})
	}
}

func TestParseTextPlan_CutPlan(t *testing.T) {
	text := readRecordedPlan(t, "recorded_pgsm24_cut.txt")
	require.Len(t, text, pgsmPlanTextLimit)

	rows := parseTextPlan(text)

	require.Len(t, rows, 14)
	for i, row := range rows[:11] {
		assert.Equal(t, i, row.depth, "row %d", row.id)
	}
	assertPlanTableRows(t, []planRow{{
		id:       14,
		parent:   8,
		depth:    8,
		node:     strings.Repeat(" ", 44) + "->  I",
		nodeType: "I",
	}}, rows[len(rows)-1:])
}

func TestParseTextPlan_Robustness(t *testing.T) {
	tests := map[string]struct {
		text string
		want []planRow
	}{
		"empty": {text: "\n  \n", want: nil},
		"windows line ends and unknown lines": {
			text: "Seq Scan on \"Odd \"\"Name\"\".T\" x\r\n  Rows Removed by Filter: 3\r\n  something odd\r\n",
			want: []planRow{
				{id: 1, node: `Seq Scan on "Odd ""Name"".T" x`, nodeType: "Seq Scan", relation: `Odd "Name".T`,
					details: "Rows Removed by Filter: 3; something odd"},
			},
		},
		"arrow outdented below the root": {
			text: "  Limit\n->  Seq Scan on t\n",
			want: []planRow{
				{id: 1, node: "  Limit", nodeType: "Limit"},
				{id: 2, parent: 1, depth: 1, node: "->  Seq Scan on t", nodeType: "Seq Scan", relation: "t"},
			},
		},
		"verbose output and never executed": {
			text: "Seq Scan on public.t  (cost=0.00..1.00 rows=10 width=4) (never executed)\n  Output: id\n",
			want: []planRow{{id: 1, node: "Seq Scan on public.t  (cost=0.00..1.00 rows=10 width=4) (never executed)",
				nodeType: "Seq Scan", relation: "public.t", startupCost: 0, totalCost: 1, rows: json.Number("10"), width: 4,
				estimated: true, details: "Actual: never executed", output: "id"}},
		},
		"suffix markers inside a quoted name": {
			text: "Seq Scan on \"t (actual rows=5 loops=1)\"  (cost=0.00..1.00 rows=10 width=4)\n",
			want: []planRow{{id: 1, node: `Seq Scan on "t (actual rows=5 loops=1)"  (cost=0.00..1.00 rows=10 width=4)`,
				nodeType: "Seq Scan", relation: "t (actual rows=5 loops=1)", startupCost: 0, totalCost: 1,
				rows: json.Number("10"), width: 4, estimated: true}},
		},
		"measurements without costs": {
			text: "Hash Join (actual time=0.020..0.031 rows=2 loops=1)\n" +
				"  ->  Seq Scan on t (actual rows=5 loops=1)\n" +
				"  ->  Hash (never executed)\n",
			want: []planRow{
				{id: 1, node: "Hash Join (actual time=0.020..0.031 rows=2 loops=1)", nodeType: "Hash Join",
					details: "Actual: time=0.020..0.031 rows=2 loops=1"},
				{id: 2, parent: 1, depth: 1, node: "  ->  Seq Scan on t (actual rows=5 loops=1)", nodeType: "Seq Scan",
					relation: "t", details: "Actual: rows=5 loops=1"},
				{id: 3, parent: 1, depth: 1, node: "  ->  Hash (never executed)", nodeType: "Hash",
					details: "Actual: never executed"},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assertPlanTableRows(t, tc.want, parseTextPlan(tc.text))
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
			rows := parseTextPlan(text)
			require.Len(t, rows, 2)
			assert.Equal(t, filter, rows[0].conditions)
			assert.Equal(t, "real_node", rows[1].relation)
		})
	}
}

func TestParseTextPlan_CutQuotedValue(t *testing.T) {
	text := "Append\n  Filter: ('unfinished\n  ->  Seq Scan on false_node"
	rows := parseTextPlan(text)
	require.Len(t, rows, 1)
	assert.Equal(t, "Filter: ('unfinished\n  ->  Seq Scan on false_node", rows[0].conditions)

	text = "Seq Scan on \"first \"\""
	rows = parseTextPlan(text)
	require.Len(t, rows, 1)
	assert.Equal(t, `first "`, rows[0].relation)
	assert.Equal(t, `"first """`, rows[0].label.object)
}

func TestParseTextPlan_QuotedProperties(t *testing.T) {
	column := "\"it\"\"s quoted\n  ->  Seq Scan on false_node\n  still quoted\""
	text := "HashAggregate\n  Output: " + column + "\n  Group Key: " + column + "\n  ->  Seq Scan on real_node\n"
	rows := parseTextPlan(text)
	require.Len(t, rows, 2)
	assert.Equal(t, column, rows[0].output)
	assert.Equal(t, "Group Key: "+column, rows[0].details)
	assert.Equal(t, "real_node", rows[1].relation)

	sampling := "Sampling: supplier's_sample ('before\n  ->  Seq Scan on false_node\n  after')"
	text = "Sample Scan on t\n  " + sampling + "\n  ->  Result\n"
	rows = parseTextPlan(text)
	require.Len(t, rows, 2)
	assert.Equal(t, sampling, rows[0].details)
	assert.Equal(t, "Result", rows[1].nodeType)
}

func TestParseTextPlan_RawDetails(t *testing.T) {
	text := "Insert on supplier\n  Conflict Resolution: NOTHING\n" +
		"  Conflict Arbiter Indexes: supplier's_pkey\n  ->  Result\n"

	rows := parseTextPlan(text)
	require.Len(t, rows, 2)
	assert.Equal(t, "Conflict Resolution: NOTHING; Conflict Arbiter Indexes: supplier's_pkey", rows[0].details)
	assert.Equal(t, "Result", rows[1].nodeType)
	assert.Equal(t, rows[0].id, rows[1].parent)

	text = "Custom Scan (provider\")\n  ->  Seq Scan on t\n"
	rows = parseTextPlan(text)
	require.Len(t, rows, 2)
	assert.Equal(t, `Custom Scan (provider")`, rows[0].node)
	assert.Equal(t, "t", rows[1].relation)
}

func TestParseTextPlan_CTERawName(t *testing.T) {
	text := "Result\n  CTE Sales Filter: sales' forecast\n    ->  Seq Scan on t"
	rows := parseTextPlan(text)
	require.Len(t, rows, 2)
	assert.Equal(t, "CTE Sales Filter: sales' forecast", rows[1].relationship)

	name := "sales\n  ->  Seq Scan on false_node"
	text = "\n  \nCTE Scan on \"" + name + "\"\n"
	rows = parseTextPlan(text)
	require.Len(t, rows, 1)
	assert.Equal(t, name, rows[0].label.alias)
}

func TestParseTextPlan_MultilineCTEHeader(t *testing.T) {
	// PostgreSQL prints the materialized CTE's name raw in the header and quoted in the scan.
	for _, name := range []string{"sales\nforecast", "\nforecast"} {
		text := "Seq Scan on fp_outer\n  Filter: (id > (InitPlan 2).col1)\n  InitPlan 2\n" +
			"    ->  Aggregate\n          CTE " + name + "\n            ->  Seq Scan on fp_inner\n" +
			"                  Filter: (qty > 1)\n          ->  CTE Scan on \"" + name + "\""
		for _, plan := range []string{text, pgsmFingerprintText(text, false)} {
			rows := parseTextPlan(plan)
			require.Len(t, rows, 4)
			assert.Equal(t, rows[1].id, rows[2].parent)
			assert.Equal(t, "CTE "+name, rows[2].relationship)
			assert.Equal(t, rows[1].id, rows[3].parent)
			assert.Empty(t, rows[3].relationship)
			assert.Equal(t, name, rows[3].label.alias)
		}
	}

	// A recorded plan can end in the raw name, before the CTE's first child.
	cut := "Result\n  CTE sales\n->  forecast"
	assert.Len(t, parseTextPlan(cut), 1)
	assert.Equal(t, "Result", pgsmFingerprintText(cut, true))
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

func assertPlanTableRows(t *testing.T, want, got []planRow) {
	t.Helper()
	for i := range got {
		got[i].label = planLabel{}
	}
	assert.Equal(t, want, got)
}
