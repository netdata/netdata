// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func parsePlanFixture(t *testing.T, name string) *Plan {
	t.Helper()
	plan, err := ParseJSON([]byte(readPlanFixture(t, name)))
	require.NoError(t, err)
	return plan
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
			for _, r := range planRows(parsePlanFixture(t, tc.fixture).root) {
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
