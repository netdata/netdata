// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fingerprintIndexScan = `Index Scan using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (id = 42)
  Filter: (status = 'open'::text)`

const fingerprintHashJoin = `Hash Join  (cost=31.00..120.00 rows=100 width=16)
  Hash Cond: (o.customer_id = c.id)
  ->  Seq Scan on orders o  (cost=0.00..80.00 rows=100 width=8)
        Filter: (status = 'open'::text)
  ->  Hash  (cost=21.00..21.00 rows=1000 width=8)
        ->  Seq Scan on customers c  (cost=0.00..21.00 rows=1000 width=8)`

const fingerprintPartitions = `Append  (cost=0.00..200.00 rows=20 width=8)
  ->  Seq Scan on ev1 ev_1  (cost=0.00..100.00 rows=10 width=8)
        Filter: (ev_1.v > 5)
  ->  Seq Scan on ev2 ev_2  (cost=0.00..100.00 rows=10 width=8)
        Filter: (ev_2.v > 5)`

func TestPlanFingerprint_TextPlans(t *testing.T) {
	tests := map[string]struct {
		base    string
		variant string
		same    bool
	}{
		"other literals and estimates": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_pkey on orders o  (cost=0.42..12.50 rows=3 width=8)
  Index Cond: (id = 7)
  Filter: (status = 'closed'::text)`,
			same: true,
		},
		"parameters instead of literals": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (id = $1)
  Filter: (status = $2::text)`,
			same: true,
		},
		"another relation alias": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_pkey on orders x  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (id = 42)
  Filter: (status = 'open'::text)`,
			same: true,
		},
		"measurements, output and details": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8) (actual time=0.010..0.011 rows=1 loops=1)
  Output: o.id, o.status
  Index Cond: (id = 42)
  Filter: (status = 'open'::text)
  Rows Removed by Filter: 3
  Buffers: shared hit=4`,
			same: true,
		},
		"another scan method": {
			base: fingerprintIndexScan,
			variant: `Index Only Scan using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (id = 42)
  Filter: (status = 'open'::text)`,
		},
		"another scan direction": {
			base: fingerprintIndexScan,
			variant: `Index Scan Backward using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (id = 42)
  Filter: (status = 'open'::text)`,
		},
		"another index": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_status_id_idx on orders o  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (id = 42)
  Filter: (status = 'open'::text)`,
		},
		"another condition column": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8)
  Index Cond: (customer_id = 42)
  Filter: (status = 'open'::text)`,
		},
		"a condition moved to a filter": {
			base: fingerprintIndexScan,
			variant: `Index Scan using orders_pkey on orders o  (cost=0.29..8.31 rows=1 width=8)
  Filter: ((id = 42) AND (status = 'open'::text))`,
		},
		"another join method": {
			base: fingerprintHashJoin,
			variant: `Merge Join  (cost=31.00..120.00 rows=100 width=16)
  Merge Cond: (o.customer_id = c.id)
  ->  Seq Scan on orders o  (cost=0.00..80.00 rows=100 width=8)
        Filter: (status = 'open'::text)
  ->  Hash  (cost=21.00..21.00 rows=1000 width=8)
        ->  Seq Scan on customers c  (cost=0.00..21.00 rows=1000 width=8)`,
		},
		"another join order": {
			base: fingerprintHashJoin,
			variant: `Hash Join  (cost=31.00..120.00 rows=100 width=16)
  Hash Cond: (o.customer_id = c.id)
  ->  Seq Scan on customers c  (cost=0.00..21.00 rows=1000 width=8)
  ->  Hash  (cost=21.00..21.00 rows=1000 width=8)
        ->  Seq Scan on orders o  (cost=0.00..80.00 rows=100 width=8)
              Filter: (status = 'open'::text)`,
		},
		"a new partition scanned like the others": {
			base: fingerprintPartitions,
			variant: fingerprintPartitions + `
  ->  Seq Scan on ev3 ev_3  (cost=0.00..100.00 rows=10 width=8)
        Filter: (ev_3.v > 5)`,
			same: true,
		},
		"partitions in another order": {
			base: fingerprintPartitions,
			variant: `Append  (cost=0.00..200.00 rows=20 width=8)
  ->  Seq Scan on ev2 ev_2  (cost=0.00..100.00 rows=10 width=8)
        Filter: (ev_2.v > 5)
  ->  Seq Scan on ev1 ev_1  (cost=0.00..100.00 rows=10 width=8)
        Filter: (ev_1.v > 5)`,
			same: true,
		},
		"a partition scanned another way": {
			base: fingerprintPartitions,
			variant: `Append  (cost=0.00..200.00 rows=20 width=8)
  ->  Seq Scan on ev1 ev_1  (cost=0.00..100.00 rows=10 width=8)
        Filter: (ev_1.v > 5)
  ->  Index Scan using ev2_v_idx on ev2 ev_2  (cost=0.29..8.31 rows=10 width=8)
        Index Cond: (ev_2.v > 5)`,
		},
		"a subplan": {
			base: readRecordedPlan(t, "recorded_pgsm24_subplan.txt"),
			variant: strings.Replace(readRecordedPlan(t, "recorded_pgsm24_subplan.txt"),
				"Index Scan Backward using p3_orders_pkey", "Index Scan using p3_orders_pkey", 1),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			base := planFingerprint(parseTextPlan(tc.base))
			variant := planFingerprint(parseTextPlan(tc.variant))
			require.Len(t, base, fingerprintHexLength)
			if tc.same {
				assert.Equal(t, base, variant)
			} else {
				assert.NotEqual(t, base, variant)
			}
		})
	}
}

func TestPlanFingerprint_JSONPlans(t *testing.T) {
	estimate := regexp.MustCompile(`"(Startup Cost|Total Cost|Plan Rows|Plan Width)": [0-9.]+`)
	join := readPlanJSON(t, "pg17_generic_join.json")
	partitions := readPlanJSON(t, "pg17_generic_partition_parallel.json")

	tests := map[string]struct {
		base    string
		variant string
		same    bool
	}{
		"other estimates": {
			base:    join,
			variant: estimate.ReplaceAllString(join, `"$1": 7`),
			same:    true,
		},
		"another join method": {
			base:    join,
			variant: strings.Replace(join, `"Node Type": "Hash Join"`, `"Node Type": "Merge Join"`, 1),
		},
		"another index": {
			base: join,
			variant: strings.Replace(
				join,
				`"Index Name": "orders_customer_idx"`,
				`"Index Name": "orders_customer_status_idx"`,
				1,
			),
		},
		"a renamed partition scanned alike": {
			base:    partitions,
			variant: strings.ReplaceAll(strings.ReplaceAll(partitions, "ev2", "ev9"), "ev_2", "ev_9"),
			same:    true,
		},
		"a partition scanned another way": {
			base:    partitions,
			variant: strings.Replace(partitions, `"Node Type": "Seq Scan"`, `"Node Type": "Bitmap Heap Scan"`, 1),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.NotEqual(t, tc.base, tc.variant, "the variant must change the fixture")
			base := jsonPlanFingerprint(t, tc.base)
			variant := jsonPlanFingerprint(t, tc.variant)
			if tc.same {
				assert.Equal(t, base, variant)
			} else {
				assert.NotEqual(t, base, variant)
			}
		})
	}
}

func jsonPlanFingerprint(t *testing.T, data string) string {
	t.Helper()
	plan, err := parseExplainJSON([]byte(data))
	require.NoError(t, err)
	return planFingerprint(planRows(plan.root))
}

func TestPlanFingerprint_Empty(t *testing.T) {
	assert.Empty(t, planFingerprint(nil))
	assert.Empty(t, planFingerprint(parseTextPlan("")))
}

func TestPlanFingerprint_TruncatedText(t *testing.T) {
	full := readRecordedPlan(t, "recorded_pgsm24_subplan.txt")
	complete := full[:strings.LastIndexByte(full, '\n')]
	cut := full[:len(full)-5] // inside the last line

	assert.Equal(t, complete, completePlanLines(cut))
	assert.Equal(t, planFingerprint(parseTextPlan(complete)), planFingerprint(parseTextPlan(completePlanLines(cut))))
	assert.NotEqual(t, planFingerprint(parseTextPlan(full)), planFingerprint(parseTextPlan(cut)),
		"a cut last line must not pass for a complete plan")
	assert.Empty(t, completePlanLines("Seq Scan on orders"))
}

func TestNormalizePlanExpr(t *testing.T) {
	tests := map[string]struct {
		expr        string
		unqualified bool
		want        string
	}{
		"integer":                   {expr: "(id = 42)", want: "(id = ?)"},
		"negative number":           {expr: "(v > -5)", want: "(v > -?)"},
		"decimal and exponent":      {expr: "(x = 1.5e-3)", want: "(x = ?)"},
		"string with cast":          {expr: "(status = 'open'::text)", want: "(status = ?::text)"},
		"string with doubled quote": {expr: "(name = 'it''s')", want: "(name = ?)"},
		"date literal":              {expr: "(ts >= '2026-01-01'::date)", want: "(ts >= ?::date)"},
		"parameter":                 {expr: "(o.v > $12)", want: "(o.v > ?)"},
		"identifier with digits":    {expr: "(col2 = c3.col4)", want: "(col2 = c3.col4)"},
		"quoted identifier":         {expr: `("Weird 1" = 'x')`, want: `("Weird 1" = ?)`},
		"array":                     {expr: "(id = ANY ('{1,2,3}'::integer[]))", want: "(id = ANY (?::integer[]))"},
		"initplan reference":        {expr: "(c.region = (InitPlan 2).col1)", want: "(c.region = (InitPlan ?).col1)"},
		"qualifiers kept": {
			expr: "((ev_1.ts >= $1) AND (ev_1.v > $2))",
			want: "((ev_1.ts >= ?) AND (ev_1.v > ?))",
		},
		"qualifiers dropped": {
			expr:        "((ev_1.ts >= $1) AND (ev_1.v > $2))",
			unqualified: true,
			want:        "((ts >= ?) AND (v > ?))",
		},
		"quoted qualifier dropped": {expr: `("Ev 1".ts = $1)`, unqualified: true, want: "(ts = ?)"},
		"schema and table dropped": {expr: "(app.ev1.v > 5)", unqualified: true, want: "(v > ?)"},
		"initplan column kept": {
			expr:        "(c.region = (InitPlan 2).col1)",
			unqualified: true,
			want:        "(region = (InitPlan ?).col1)",
		},
		"unterminated string":        {expr: "(name = 'open", want: "(name = ?"},
		"text without any constants": {expr: "(a.x = b.y)", want: "(a.x = b.y)"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, normalizePlanExpr(tc.expr, tc.unqualified))
		})
	}
}

func TestRenderPlanText(t *testing.T) {
	tests := map[string]struct {
		fixture string
		want    string
	}{
		"join": {
			fixture: "pg17_generic_join.json",
			want: `Limit  (cost=969.83..969.83 rows=1 width=43)
  ->  Sort  (cost=969.83..969.84 rows=2 width=43)
        Sort Key: (count(*)) DESC
        ->  HashAggregate  (cost=969.80..969.82 rows=2 width=43)
              Group Key: c.region
              Planned Partitions: 0
              ->  Hash Join  (cost=267.38..907.30 rows=8333 width=7)
                    Hash Cond: (o.customer_id = c.id)
                    Inner Unique: true
                    ->  Bitmap Heap Scan on app.orders o  (cost=211.38..829.38 rows=8333 width=8)
                          Filter: (o.status = $1)
                          Recheck Cond: (o.customer_id > $2)
                          ->  Bitmap Index Scan on orders_customer_idx  (cost=0.00..209.29 rows=16667 width=0)
                                Index Cond: (o.customer_id > $2)
                    ->  Hash  (cost=31.00..31.00 rows=2000 width=7)
                          ->  Seq Scan on app.customers c  (cost=0.00..31.00 rows=2000 width=7)`,
		},
		"subplans": {
			fixture: "pg17_initplan_cte.json",
			want: `Nested Loop Semi Join  (cost=1230.40..1485.10 rows=334 width=12)
  Inner Unique: false
  CTE big
    ->  HashAggregate  (cost=1118.00..1143.00 rows=2000 width=36)
          Group Key: orders.customer_id
          Planned Partitions: 0
          ->  Seq Scan on app.orders  (cost=0.00..868.00 rows=50000 width=8)
  InitPlan 2
    ->  Aggregate  (cost=36.00..36.01 rows=1 width=32)
          ->  Seq Scan on app.customers  (cost=0.00..31.00 rows=2000 width=3)
  ->  Hash Join  (cost=51.10..93.44 rows=334 width=16)
        Hash Cond: (c.id = big.customer_id)
        Inner Unique: true
        ->  Seq Scan on app.customers c  (cost=0.00..36.00 rows=1000 width=12)
              Filter: (c.region = (InitPlan 2).col1)
        ->  Hash  (cost=48.64..48.64 rows=197 width=4)
              ->  HashAggregate  (cost=46.67..48.64 rows=197 width=4)
                    Group Key: big.customer_id
                    Planned Partitions: 0
                    ->  CTE Scan on big  (cost=0.00..45.00 rows=667 width=4)
                          Filter: (big.s > $1)
  ->  Index Scan using orders_customer_idx on app.orders o  (cost=0.29..2.51 rows=12 width=4)
        Filter: (o.status = $2)
        Index Cond: (o.customer_id = c.id)`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			plan, err := parseExplainJSON([]byte(readPlanJSON(t, tc.fixture)))
			require.NoError(t, err)
			text := renderPlanText(plan.root)
			assert.Equal(t, tc.want, text)
			// The rendering reads back as a plan of the same shape.
			assert.Len(t, parseTextPlan(text), len(planRows(plan.root)))
		})
	}
}
