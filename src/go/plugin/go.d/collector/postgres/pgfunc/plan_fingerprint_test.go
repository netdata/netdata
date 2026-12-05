// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

func TestPlanFingerprint_UnseenScanBindings(t *testing.T) {
	// pg_stat_monitor's cost-only reorder on a self-join. The normalized root fills the
	// fingerprint budget, so neither of the scans supplying the column qualifiers fits.
	const first = "fn_a_where_prices_and_product_identity_concur_as_expected"
	const second = "fn_b_where_prices_and_product_identity_concur_as_expected"
	var left, right []string
	for _, col := range []string{"a", "b", "c", "d"} {
		left = append(left, fmt.Sprintf("%s(x.%s, y.%s)", first, col, col))
	}
	for _, col := range []string{"e", "f", "g", "h"} {
		right = append(right, fmt.Sprintf("%s(y.%s, x.%s)", second, col, col))
	}
	plan := func(terms []string) string {
		return "Nested Loop\n  Join Filter: (" + strings.Join(terms, " AND ") + ")\n" +
			"  ->  Seq Scan on plan_gate_join x\n  ->  Materialize\n        ->  Seq Scan on plan_gate_join y"
	}
	fp := func(text string, cut bool) string {
		rows := parseTextPlan(pgsmFingerprintText(text, cut))
		require.Len(t, rows, 1)
		return planFingerprint(rows)
	}
	base := plan(slices.Concat(left, right))
	reordered := plan(slices.Concat(right, left))
	require.Len(t, base, 694)
	want := fp(base, false)
	assert.Equal(t, want, fp(reordered, false))
	renamed := strings.NewReplacer("x.", "outer_row.", "y.", "inner_row.", "join x", "join outer_row", "join y", "join inner_row")
	assert.Equal(t, want, fp(renamed.Replace(reordered), false))
	cut := base + "\n        Filter: (x.a = '" + strings.Repeat("a", pgsmPlanTextLimit)
	assert.Equal(t, want, fp(cut[:pgsmPlanTextLimit], true))

	fingerprint := func(filter string) string {
		return planFingerprint(parseTextPlan("Nested Loop\n  Join Filter: (" + filter + ")"))
	}
	assert.NotEqual(t, fingerprint("f(x.a, x.b)"), fingerprint("f(x.a, y.b)"))
	assert.Equal(t, fingerprint("f(x.a) AND g(x.b)"), fingerprint("f(x.a) AND g(y.b)"))
}

// pg_stat_monitor records a plan for each alias spelling even when the query ID and the scan inputs agree.
func TestPlanFingerprint_SelfJoinBindings(t *testing.T) {
	plan := func(left, right, condition string) string {
		return "Hash Join\n  Hash Cond: (" + condition + ")\n  ->  Seq Scan on orders " + left +
			"\n  ->  Hash\n        ->  Seq Scan on orders " + right
	}
	fp := func(text string) string { return planFingerprint(parseTextPlan(pgsmFingerprintText(text, false))) }
	want := fp(plan("a", "b", "a.customer = b.seller"))
	assert.Equal(t, want, fp(plan(`"buyer orders"`, "s", `"buyer orders".customer = s.seller`)))
	assert.NotEqual(t, want, fp(plan("a", "b", "b.customer = a.seller")))
	assert.Equal(t, fp(plan("a", "b", "to_jsonb(a.*) <> to_jsonb(b.*)")),
		fp(plan("buyer", "seller", "to_jsonb(buyer.*) <> to_jsonb(seller.*)")))

	const raw = `[{"Plan":{"Node Type":"Hash Join","Hash Cond":"(a.customer = b.seller)","Plans":[
		{"Node Type":"Seq Scan","Schema":"app","Relation Name":"orders","Alias":"a"},
		{"Node Type":"Seq Scan","Schema":"app","Relation Name":"orders","Alias":"b"}]}}]`
	renamed := strings.NewReplacer(`"a"`, `"buyer"`, "a.customer", "buyer.customer",
		`"b"`, `"seller"`, "b.seller", "seller.seller").Replace(raw)
	assert.Equal(t, jsonPlanFingerprint(t, raw), jsonPlanFingerprint(t, renamed))
}

// PostgreSQL 17 reverses the build input for the same prepared query under UNION ALL
// when the selective parameter moves from one side of the self-join to the other.
func TestPlanFingerprint_AppendSelfJoin(t *testing.T) {
	const member = `  ->  Hash Join
        Hash Cond: (b.k = a.k)
        Join Filter: (a.customer <> b.seller)
        ->  Seq Scan on orders b
              Filter: (x < 9000)
        ->  Hash
              ->  Seq Scan on orders a
                    Filter: (x < 10)`
	swapped := strings.NewReplacer("b.k = a.k", "a.k = b.k", "orders a", "orders b", "orders b", "orders a").Replace(member)
	alike := strings.NewReplacer("orders b", "archive rhs", "orders a", "archive lhs", "b.", "rhs.", "a.", "lhs.").Replace(member)
	fp := func(text string) string { return planFingerprint(parseTextPlan(pgsmFingerprintText(text, false))) }
	for _, appendNode := range []string{"Append", "Merge Append"} {
		plan := func(members ...string) string {
			return appendNode + "\n" + strings.Join(members, "\n") + "\n  ->  Result"
		}
		require.NotEqual(t, fp(plan(member)), fp(plan(swapped)))
		require.Equal(t, fp(plan(member)), fp(plan(alike, member)))
		require.Equal(t, fp(plan(member, swapped)), fp(plan(swapped, member)))
		require.NotEqual(t, fp(plan(member, swapped)), fp(plan(member, alike)))
	}
	// Alike members consume one share of the prefix budget. Distinct bindings consume two.
	// The long predicate on the sibling scan puts it near the 512-byte cutoff.
	const tail = "\n  ->  Seq Scan on dims\n        Filter: ("
	suffix := tail + strings.Repeat("flag OR ", 12) + "other_flag)"
	covered := func(second string) bool {
		members := strings.ReplaceAll(member+"\n"+second, "\n", "\n      ")
		text := "Nested Loop\n  ->  Append\n      " + members + suffix
		require.Less(t, len(text), pgsmPlanTextLimit)
		return strings.HasSuffix(pgsmFingerprintText(text, false), suffix)
	}
	require.True(t, covered(alike))
	require.False(t, covered(swapped))
}

func TestPlanFingerprint_FunctionScan(t *testing.T) {
	// PostgreSQL prints the same bare target for a single function and for an alias on ROWS FROM.
	fp := func(text string) string { return planFingerprint(parseTextPlan(pgsmFingerprintText(text, false))) }
	for _, target := range []string{"f", "g", "generate_series", "generate_series g", `"App"."Series" "row alias"`} {
		line := "Function Scan on " + target
		require.Equal(t, fp("Function Scan on f"), fp(line), target)
		require.Equal(t, line, parseTextPlan(line)[0].node)
	}
	join := func(target, condition string) string {
		return "Nested Loop\n  Join Filter: (" + condition + ")\n  ->  Function Scan on " + target + "\n  ->  Seq Scan on orders o"
	}
	require.Equal(t, fp(join("f", "f.k > o.k")), fp(join("generate_series g", "g.k > o.k")))
	require.NotEqual(t, fp(join("f", "f.k > o.k")), fp(join("f", "o.k > f.k")))

	// A longer alias cannot push a following scan out of pg_stat_monitor's normalized prefix.
	const head = "Nested Loop\n  ->  Function Scan on "
	tail := "\n  ->  Seq Scan on items\n        Filter: (" + strings.Repeat("flag OR ", 52) + "other_flag)"
	short := head + "f" + tail
	long := head + strings.Repeat("x", 63) + tail
	require.True(t, strings.HasSuffix(pgsmFingerprintText(short, false), tail))
	require.True(t, strings.HasSuffix(pgsmFingerprintText(long, false), tail))

	const scan = `{"Node Type":"Function Scan","Function Name":"series","Schema":"app","Alias":"f"}`
	for _, root := range []string{scan, `{"Node Type":"Append","Plans":[` + scan + `,{"Node Type":"Result"}]}`} {
		raw := `[{"Plan":` + root + `}]`
		require.Equal(t, jsonPlanFingerprint(t, raw), jsonPlanFingerprint(t, strings.Replace(raw, `"f"`, `"g"`, 1)))
		require.NotEqual(t, jsonPlanFingerprint(t, raw), jsonPlanFingerprint(t, strings.Replace(raw, `"series"`, `"other"`, 1)))
	}
}

func TestPlanFingerprint_QuotedIdentifiersAndLiterals(t *testing.T) {
	a := `[{"Plan":{"Node Type":"Seq Scan","Schema":"app.schema","Relation Name":"orders"}}]`
	b := `[{"Plan":{"Node Type":"Seq Scan","Schema":"app","Relation Name":"schema.orders"}}]`
	assert.NotEqual(t, jsonPlanFingerprint(t, a), jsonPlanFingerprint(t, b))
	fp := func(text string) string { return planFingerprint(parseTextPlan(pgsmFingerprintText(text, false))) }
	assert.NotEqual(t, fp(`Seq Scan on "app.schema".orders`), fp(`Seq Scan on app."schema.orders"`))
	assert.Equal(t, fp("Seq Scan on t\n  Filter: (s = 'abc'::text)"),
		fp("Seq Scan on t\n  Filter: (s = 'a\n  ->  Result\nb'::text)"))
}

func TestPgsmFingerprintText_AliasLength(t *testing.T) {
	text := readRecordedPlan(t, "recorded_pgsm24_cte_initplan.txt")
	long := strings.Replace(text, "p3_orders p3_orders_1\n", "p3_orders "+strings.Repeat("x", 63)+"\n", 1)
	fp := func(text string) string { return planFingerprint(parseTextPlan(pgsmFingerprintText(text, false))) }
	assert.Equal(t, fp(text), fp(long))
}

// valuePlan returns a plan of one condition, as PostgreSQL prints a plan of "SELECT count(*) FROM t WHERE ..." without
// costs.
func valuePlan(scan, condition string) string {
	return "Aggregate\n  ->  " + scan + "\n        " + condition
}

// The plans PostgreSQL 14 and 17 print alike for one statement with other values: the statement with literals, the
// custom plans of the prepared statement and its generic plan.
func TestPlanFingerprint_OtherValues(t *testing.T) {
	const (
		seqScan  = "Seq Scan on t"
		pkeyScan = "Index Only Scan using t_pkey on t"
		tsScan   = "Index Only Scan using t_ts on t"
	)
	tests := map[string]struct {
		plans []string
		same  bool
	}{
		"integer": {
			plans: []string{
				valuePlan(pkeyScan, "Index Cond: (id = 5)"),
				valuePlan(pkeyScan, "Index Cond: (id = '-5'::integer)"),
				valuePlan(pkeyScan, "Index Cond: (id = $1)"),
			},
			same: true,
		},
		"numeric": {
			plans: []string{
				valuePlan(seqScan, "Filter: (n > 1.5)"),
				valuePlan(seqScan, "Filter: (n > '-1.5'::numeric)"),
				valuePlan(seqScan, "Filter: (n > '7'::numeric)"),
				valuePlan(seqScan, "Filter: (n > $1)"),
			},
			same: true,
		},
		"text": {
			plans: []string{
				valuePlan("Index Only Scan using t_s on t", "Index Cond: (s = 'abc'::text)"),
				valuePlan("Index Only Scan using t_s on t", "Index Cond: (s = 'it''s'::text)"),
				valuePlan("Index Only Scan using t_s on t", "Index Cond: (s = $1)"),
			},
			same: true,
		},
		"a type name in several words": {
			plans: []string{
				valuePlan(tsScan, "Index Cond: ((ts >= '2026-01-02 00:00:00'::timestamp without time zone) AND "+
					"(ts < '2026-01-03 00:00:00'::timestamp without time zone))"),
				valuePlan(tsScan, "Index Cond: ((ts >= $1) AND (ts < $2))"),
			},
			same: true,
		},
		"timestamp with time zone": {
			plans: []string{
				valuePlan(seqScan, "Filter: (tz > '2026-01-30 00:00:00+00'::timestamp with time zone)"),
				valuePlan(seqScan, "Filter: (tz > $1)"),
			},
			same: true,
		},
		"double precision": {
			plans: []string{
				valuePlan(seqScan, "Filter: (f > '74000.5'::double precision)"),
				valuePlan(seqScan, "Filter: (f > '-1'::double precision)"),
				valuePlan(seqScan, "Filter: (f > $1)"),
			},
			same: true,
		},
		"bigint column": {
			plans: []string{
				valuePlan("Index Only Scan using t_b on t", "Index Cond: (b = 5000)"),
				valuePlan("Index Only Scan using t_b on t", "Index Cond: (b = '5000'::bigint)"),
				valuePlan("Index Only Scan using t_b on t", "Index Cond: (b = '-5'::integer)"),
				valuePlan("Index Only Scan using t_b on t", "Index Cond: (b = '-5'::bigint)"),
				valuePlan("Index Only Scan using t_b on t", "Index Cond: (b = $1)"),
			},
			same: true,
		},
		"array": {
			plans: []string{
				valuePlan(pkeyScan, "Index Cond: (id = ANY ('{1,2,3}'::integer[]))"),
				valuePlan(pkeyScan, "Index Cond: (id = ANY ($1))"),
			},
			same: true,
		},
		"IN list": {
			plans: []string{
				valuePlan(pkeyScan, "Index Cond: (id = ANY ('{1,2,3}'::integer[]))"),
				valuePlan(pkeyScan, "Index Cond: (id = ANY ('{-1,2,3}'::integer[]))"),
				valuePlan(pkeyScan, "Index Cond: (id = ANY (ARRAY[$1, $2, $3]))"),
			},
			same: true,
		},
		"parameter cast": {
			plans: []string{
				valuePlan("Index Only Scan using t_v on t", "Index Cond: (v = 'v7'::text)"),
				valuePlan("Index Only Scan using t_v on t", "Index Cond: (v = ($1)::text)"),
			},
			same: true,
		},
		"array constructor": {
			plans: []string{
				valuePlan(seqScan, "Filter: (arr @> '{3}'::integer[])"),
				valuePlan(seqScan, "Filter: (arr @> ARRAY[$1])"),
			},
			same: true,
		},
		"parameter expression": {
			plans: []string{
				valuePlan(tsScan, "Index Cond: (ts > '2026-01-31 00:00:00'::timestamp without time zone)"),
				valuePlan(tsScan, "Index Cond: (ts > ($1 - $2))"),
			},
			same: true,
		},
		"index condition and filter": {
			plans: []string{
				valuePlan("Index Scan using t_s on t", "Index Cond: (s = 'x5'::text)\n"+
					"        Filter: ((b > 10) AND (f < '100.5'::double precision))"),
				valuePlan("Index Scan using t_s on t", "Index Cond: (s = 'x5'::text)\n"+
					"        Filter: ((b > '10'::bigint) AND (f < '100.5'::double precision))"),
				valuePlan("Index Scan using t_s on t", "Index Cond: (s = $2)\n"+
					"        Filter: ((b > $1) AND (f < $3))"),
			},
			same: true,
		},
		"conditions in another order": {
			// The generic plan does not know the array's length: it estimates the array condition dearer and puts it last.
			plans: []string{
				valuePlan(seqScan, "Filter: ((n = ANY ('{1,2}'::numeric[])) AND (lower(s) = 'x'::text))"),
				valuePlan(seqScan, "Filter: ((lower(s) = lower($1)) AND (n = ANY ($2)))"),
			},
			same: true,
		},
		"partitions pruned for the values": {
			plans: []string{
				valuePlan("Seq Scan on p1 p", "Filter: (k = 5)"),
				valuePlan("Seq Scan on p2 p", "Filter: (k = 150)"),
				`Aggregate
  ->  Append
        Subplans Removed: 1
        ->  Seq Scan on p1 p_1
              Filter: (k = $1)`,
			},
		},
		"a condition simplified for the values": {
			plans: []string{
				valuePlan(seqScan, "Filter: ok"),
				valuePlan(seqScan, "Filter: (NOT ok)"),
				valuePlan(seqScan, "Filter: (ok = $1)"),
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var fingerprints []string
			for _, plan := range tc.plans {
				fingerprints = append(fingerprints, planFingerprint(parseTextPlan(plan)))
			}
			if tc.same {
				for i, f := range fingerprints[1:] {
					assert.Equal(t, fingerprints[0], f, tc.plans[i+1])
				}
			} else {
				assert.Len(t, slices.Compact(slices.Sorted(slices.Values(fingerprints))), len(fingerprints))
			}
		})
	}
}

// PostgreSQL folds value-only calls in custom plans and prints their SQL syntax in generic plans.
func TestPlanFingerprint_SQLValueFunctions(t *testing.T) {
	pairs := []struct{ custom, generic string }{
		{"seconds > 86400.000000", "seconds > EXTRACT(epoch FROM $1)"},
		{"label = 'xab'::text", "label = SUBSTRING($1 FROM 2 FOR 3)"},
		{"label = 'ab'::text", "label = TRIM(BOTH 'x'::text FROM $1)"},
		{"seconds > '1'::numeric", "seconds > (POSITION(('x'::text) IN ($1)))::numeric"},
		{"label = 'axb'::text", "label = OVERLAY($1 PLACING 'x'::text FROM 2 FOR 0)"},
		{"label = 'ab'::text", "label = NORMALIZE($1, NFC)"},
		{"n = 1", "n = (XMLEXISTS(('/a'::text) PASSING ($2)))::integer"},
	}
	fingerprint := func(predicate string) string {
		return planFingerprint(parseTextPlan(valuePlan("Seq Scan on t", "Filter: ("+predicate+")")))
	}
	for _, pair := range pairs {
		assert.Equal(t, fingerprint(pair.custom), fingerprint(pair.generic), pair.generic)
	}

	// A field in EXTRACT is syntax, but the same word can also be the input column.
	assert.NotEqual(t, fingerprint("v > EXTRACT(epoch FROM epoch)"), fingerprint("v > EXTRACT(year FROM epoch)"))
	assert.NotEqual(t, fingerprint("v > EXTRACT(epoch FROM epoch)"), fingerprint("v > EXTRACT(epoch FROM $1)"))
	assert.NotEqual(t, fingerprint("n > POSITION(($1) IN (label))"), fingerprint("n > POSITION(($1) IN ($2))"))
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

func TestPgsmFingerprintText(t *testing.T) {
	// The top of the three cut plans, which all of them hold whole: the first node that follows does not fit the budget.
	covered := `Aggregate
  Filter: (max(a.status) <> 'x'::text)
  ->  Nested Loop
        ->  Nested Loop
              ->  Nested Loop
                    ->  Nested Loop
                          ->  Nested Loop
                                ->  Nested Loop
                                      ->  Nested Loop
                                            ->  Nested Loop
                                                  ->  Nested Loop`

	// A condition of 50 alternatives takes 600 bytes with its constants replaced.
	overBudget := "Filter: (" + strings.TrimSuffix(strings.Repeat("(x = 1) OR ", 50), " OR ") + ")"
	require.Greater(t, len(normalizePlanExpr(overBudget, nil)), pgsmFingerprintBudget)

	tests := map[string]struct {
		text      string
		truncated bool
		want      string
	}{
		"a plan within the budget": {
			text: fingerprintHashJoin,
			want: fingerprintHashJoin,
		},
		"a plan over the budget": {
			text: readRecordedPlan(t, "recorded_pgsm24_cut_short_literal.txt"),
			want: covered,
		},
		"union members count each": {
			text: "Append\n  ->  Seq Scan on t\n        Filter: (x = 1)\n  ->  Seq Scan on u\n        " + overBudget,
			want: "Append\n  ->  Seq Scan on t\n        Filter: (x = 1)",
		},
		"a top node over the budget": {
			text: "Seq Scan on t\n  " + overBudget + "\n  ->  Seq Scan on u",
			want: "Seq Scan on t\n  " + overBudget,
		},
		"a cut top node keeps its line": {
			text:      "Seq Scan on t\n  Filter: (s = ANY ('{" + strings.Repeat("a,", 600),
			truncated: true,
			want:      "Seq Scan on t",
		},
		"a cut line alone": {
			text:      "Seq Scan on t",
			truncated: true,
			want:      "",
		},
	}
	// pg_stat_monitor 2.4 recorded these for one statement with a literal of 1, 120 and 400 characters: each cut
	// after other nodes.
	for _, name := range []string{"short", "longer", "long"} {
		tests["a plan cut with a "+name+" literal"] = struct {
			text      string
			truncated bool
			want      string
		}{
			text:      readRecordedPlan(t, "recorded_pgsm24_cut_"+name+"_literal.txt"),
			truncated: true,
			want:      covered,
		}
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := pgsmFingerprintText(tc.text, tc.truncated)
			if tc.want == covered {
				// The literal of the plan stays as recorded: compare the fingerprints.
				assert.Equal(t, planFingerprint(parseTextPlan(tc.want)), planFingerprint(parseTextPlan(got)), got)
				assert.Len(t, parseTextPlan(got), len(parseTextPlan(covered)))
				return
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestPgsmFingerprintText_Partitions(t *testing.T) {
	// A join of a partitioned table, as pg_stat_monitor records it, with k partitions scanned alike.
	plan := func(k int, dims string) string {
		var b strings.Builder
		b.WriteString("Hash Join\n  Hash Cond: (e.dim_id = d.id)\n  ->  Append\n")
		for i := 1; i <= k; i++ {
			fmt.Fprintf(&b, "        ->  Seq Scan on events_2026_%02d e_%d\n", i, i)
			b.WriteString("              Filter: (ts > '2026-01-01 00:00:00'::timestamp without time zone)\n")
		}
		b.WriteString("  ->  Hash\n        ->  " + dims)
		return b.String()
	}
	const seqDims = "Seq Scan on dims d\n              Filter: (name = 'x'::text)"
	const indexDims = "Index Scan using dims_name on dims d\n              Index Cond: (name = 'x'::text)"
	fingerprint := func(text string) string {
		require.Less(t, len(text), pgsmPlanTextLimit, "pg_stat_monitor keeps the whole plan")
		return planFingerprint(parseTextPlan(pgsmFingerprintText(text, false)))
	}

	want := fingerprint(plan(1, seqDims))
	for k := 2; k <= 6; k++ {
		assert.Equal(t, want, fingerprint(plan(k, seqDims)), "%d partitions", k)
	}
	assert.NotEqual(t, fingerprint(plan(6, seqDims)), fingerprint(plan(6, indexDims)), "the nodes after the partitions count")

	other := strings.Replace(plan(6, seqDims), "Seq Scan on events_2026_03 e_3\n              Filter",
		"Index Scan using events_2026_03_ts on events_2026_03 e_3\n              Index Cond", 1)
	require.NotEqual(t, plan(6, seqDims), other)
	assert.NotEqual(t, fingerprint(plan(6, seqDims)), fingerprint(other), "a partition scanned another way counts")
}

func TestPgsmFingerprintText_CorrelatedAppend(t *testing.T) {
	const head = `Nested Loop
  ->  Nested Loop
        ->  Seq Scan on left_input a
        ->  Materialize
              ->  Seq Scan on right_input b
  ->  Append
        ->  Index Scan using c_key on items c
              Index Cond: (k = a.k)
        ->  Index Scan using d_key on items d
              Index Cond: (k = `
	tail := "\n        ->  Seq Scan on trailing e\n              Filter: (" + strings.Repeat("flag OR ", 28) + "last_flag)"
	covered := func(outer string) string { return pgsmFingerprintText(head+outer+".k)"+tail, false) }
	require.Contains(t, covered("a"), tail)
	require.NotContains(t, covered("b"), "trailing")
}

func TestPgsmFingerprintText_NestedAppend(t *testing.T) {
	plan := func(partitions int) string {
		var b strings.Builder
		b.WriteString("Append\n  ->  Limit\n        ->  Append\n")
		for i := range partitions {
			fmt.Fprintf(&b, "              ->  Seq Scan on events_%d e_%d\n                    Filter: (k > 5)\n", i, i)
		}
		b.WriteString("  ->  Seq Scan on other x\n        Filter: (x IS NOT NULL)")
		return b.String()
	}
	fp := func(text string) string {
		require.Less(t, len(text), pgsmPlanTextLimit)
		covered := pgsmFingerprintText(text, false)
		require.Contains(t, covered, "Seq Scan on other x")
		return planFingerprint(parseTextPlan(covered))
	}
	require.Equal(t, fp(plan(2)), fp(plan(8)))
}

func TestPgsmFingerprintText_PrunedPartitions(t *testing.T) {
	// The values prune a partitioned table to different partitions scanned alike: the covered nodes do not depend on
	// which partition comes first, whatever the size of the nodes after them.
	plan := func(first, second string, pad int) string {
		return "Nested Loop\n  ->  Append\n" +
			"        ->  Seq Scan on " + first + " e_1\n" +
			"              Filter: (ts > '2026-01-01'::date)\n" +
			"        ->  Seq Scan on " + second + " e_2\n" +
			"              Filter: (ts > '2026-01-01'::date)\n" +
			"  ->  Index Scan using dims_pkey on dims" + strings.Repeat("x", pad) + " d\n" +
			"        Index Cond: (id = e.dim_id)"
	}
	for pad := range pgsmFingerprintBudget {
		short := pgsmFingerprintText(plan("events_9", "events_10", pad), false)
		long := pgsmFingerprintText(plan("events_10", "events_11", pad), false)
		require.Equal(t, planFingerprint(parseTextPlan(short)), planFingerprint(parseTextPlan(long)), "pad %d", pad)
	}
}

func TestNormalizePlanExpr(t *testing.T) {
	tests := map[string]struct {
		expr        string
		unqualified bool
		want        string
	}{
		"integer":                   {expr: "(id = 42)", want: "(id = ?)"},
		"negative integer":          {expr: "(t.id = '-5'::integer)", want: "(t.id = ?)"},
		"decimal and exponent":      {expr: "(x = 1.5e-3)", want: "(x = ?)"},
		"string with cast":          {expr: "(status = 'open'::text)", want: "(status = ?)"},
		"string with doubled quote": {expr: "(name = 'it''s')", want: "(name = ?)"},
		"type in several words":     {expr: "(f > '-1'::double precision)", want: "(f > ?)"},
		"type modifier":             {expr: "(v = 'a'::character varying(20))", want: "(v = ?)"},
		"type modifier inside":      {expr: "(ts > '2026-01-02'::timestamp(3) without time zone)", want: "(ts > ?)"},
		"qualified type":            {expr: "(m = 'ok'::app.mood)", want: "(m = ?)"},
		"quoted type":               {expr: `(m = 'ok'::"Mood")`, want: "(m = ?)"},
		"array type":                {expr: "(t.id = ANY ('{1,2,3}'::integer[]))", want: "(t.id = ANY ?)"},
		"boolean":                   {expr: "(COALESCE(ok, false) = flag)", want: "(COALESCE(ok, ?) = flag)"},
		"parameter":                 {expr: "(o.v > $12)", want: "(o.v > ?)"},
		"parameter cast":            {expr: "(t.v = ($1)::text)", want: "(t.v = ?)"},
		"array of parameters":       {expr: "(id = ANY (ARRAY[$1, $2]))", want: "(id = ANY ?)"},
		"parameter expression":      {expr: "(ts > ($1 - $2))", want: "(ts > ?)"},
		"function of a parameter":   {expr: "(lower(s) = lower($1))", want: "(lower(s) = ?)"},
		"function of constants":     {expr: "(ts > pg_catalog.make_date(2026, 1, 2))", want: "(ts > ?)"},
		"column cast kept":          {expr: "((v)::text = $1)", want: "((v)::text = ?)"},
		"column cast with a modifier kept": {
			expr: "((n)::numeric(10,2) = (v)::character varying(10))",
			want: "((n)::numeric(10,2) = (v)::character varying(10))",
		},
		"constant cast with a modifier": {expr: "(n = 7.00::numeric(10,2))", want: "(n = ?)"},
		"null value":                    {expr: "(f(v, NULL::integer) = 7)", want: "(f(v, ?) = ?)"},
		"null array element":            {expr: "(v = ANY (ARRAY[NULL::integer, 7]))", want: "(v = ANY ?)"},
		"null distinct":                 {expr: "(v IS DISTINCT FROM NULL::integer)", want: "(v IS DISTINCT FROM ?)"},
		"null test kept":                {expr: "((v IS NULL) OR (w IS NOT NULL))", want: "((v IS NULL) OR (w IS NOT NULL))"},
		"operator of constants":         {expr: "(doc = ('{\"a\": 1}'::jsonb ->> 'a'::text))", want: "(doc = ?)"},
		"quoted function name":          {expr: `(v = "Norm"($1))`, want: "(v = ?)"},
		"quoted schema":                 {expr: `(v = "App".norm($1))`, want: "(v = ?)"},
		"column cast in words kept": {
			expr: "((ts)::timestamp with time zone > '2026-01-30 00:00:00+00'::timestamp with time zone)",
			want: "((ts)::timestamp with time zone > ?)",
		},
		"subscript kept":         {expr: "(arr[1] = 3)", want: "(arr[?] = ?)"},
		"identifier with digits": {expr: "(col2 = c3.col4)", want: "(col2 = c3.col4)"},
		"quoted identifier":      {expr: `("Weird (1)" = 'x')`, want: `("Weird (1)" = ?)`},
		"initplan reference":     {expr: "(c.region = (InitPlan 2).col1)", want: "(c.region = (InitPlan ?).col1)"},
		"separators inside literals and identifiers": {
			expr: `Filter: (z = 'a; b AND c' AND "a; b: c AND d" = 2); Index Cond: (a = 3)`,
			want: `Filter: ("a; b: c AND d" = ? AND z = ?); Index Cond: (a = ?)`,
		},
		"conjuncts sorted": {
			expr: "((n = ANY ('{1,2}'::numeric[])) AND (lower(s) = 'x'::text) AND (b > 10))",
			want: "((b > ?) AND (lower(s) = ?) AND (n = ANY ?))",
		},
		"conditions sorted each": {
			expr: "Index Cond: ((ts < $2) AND (ts >= $1)); Filter: ((s = $3) AND (b > $4))",
			want: "Index Cond: ((ts < ?) AND (ts >= ?)); Filter: ((b > ?) AND (s = ?))",
		},
		"conjuncts of a disjunction kept": {
			expr: "(((b > 1) AND (a > 2)) OR (c > 3))",
			want: "(((b > ?) AND (a > ?)) OR (c > ?))",
		},
		"parentheses around part of a condition": {
			expr: "(b > 1) AND (a > 2)",
			want: "(b > ?) AND (a > ?)",
		},
		"qualifiers kept": {
			expr: "((ev_1.ts >= $1) AND (ev_1.v > $2))",
			want: "((ev_1.ts >= ?) AND (ev_1.v > ?))",
		},
		"qualifiers dropped": {
			expr:        "((ev_1.ts >= $1) AND (ev_1.v > $2))",
			unqualified: true,
			want:        "((ts >= ?) AND (v > ?))",
		},
		"schema of function kept":  {expr: "(app.f(t.x) > $1)", unqualified: true, want: "(app.f(x) > ?)"},
		"schema of collation kept": {expr: `(t.x COLLATE app."fr")`, unqualified: true, want: `(x COLLATE app."fr")`},
		"escape string":            {expr: `(x = E'it\'s'::text)`, want: "(x = ?)"},
		"quoted qualifier dropped": {expr: `("Ev 1".ts = $1)`, unqualified: true, want: "(ts = ?)"},
		"schema and table dropped": {expr: "(app.ev1.v > 5)", unqualified: true, want: "(v > ?)"},
		"initplan column kept": {
			expr:        "(c.region = (InitPlan 2).col1)",
			unqualified: true,
			want:        "(region = (InitPlan ?).col1)",
		},
		"unterminated string":        {expr: "(name = 'open", want: "(name = ?"},
		"unterminated group":         {expr: "(name = ANY (ARRAY[$1, $2", want: "(name = ANY (ARRAY[?, ?"},
		"text without any constants": {expr: "(a.x = b.y)", want: "(a.x = b.y)"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var resolve qualifierResolver
			if tc.unqualified {
				resolve = omitQualifier
			}
			assert.Equal(t, tc.want, normalizePlanExpr(tc.expr, resolve))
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

// Fingerprints and rendered plans are written to the plan history journal, so their values must stay the same across
// versions: a new value for the same plan would facet it as another plan and report a spurious change. The expected
// values were produced by the released implementation for every query-plan fixture.
func TestPlanFingerprint_PinnedValues(t *testing.T) {
	type fingerprints struct {
		generic        string // planFingerprint of an EXPLAIN (FORMAT JSON) plan
		renderedSHA256 string // first 8 bytes of the SHA-256 of renderPlanText, the plan text an event carries
		recorded       string // planFingerprint of a recorded text plan
		pgsm           string // the same through the pg_stat_monitor budget, complete text
		pgsmCut        string // the same through the pg_stat_monitor budget, text flagged as cut
	}
	want := map[string]fingerprints{
		"pg13_prepare_join.json":                 {generic: "62ba724aef153774", renderedSHA256: "6da1fca42bcd768a"},
		"pg17_generic_join.json":                 {generic: "62ba724aef153774", renderedSHA256: "6da1fca42bcd768a"},
		"pg17_generic_partition_parallel.json":   {generic: "5601a8dc014fefa0", renderedSHA256: "4e0807080f79467d"},
		"pg17_initplan_cte.json":                 {generic: "41d68f0516cfff9a", renderedSHA256: "019cd948d791a53a"},
		"pg17_update.json":                       {generic: "bacc79f3c97d1182", renderedSHA256: "4fdc3d03499b16e4"},
		"recorded_analyze.txt":                   {recorded: "cf8903ef0b97906b", pgsm: "cf8903ef0b97906b", pgsmCut: "5e55e7d1a9a01461"},
		"recorded_costs.txt":                     {recorded: "cf8903ef0b97906b", pgsm: "cf8903ef0b97906b", pgsmCut: "5e55e7d1a9a01461"},
		"recorded_pgsm24_cte_initplan.txt":       {recorded: "1f84cded07715f78", pgsm: "1f84cded07715f78", pgsmCut: "f197cc6d6ca08f29"},
		"recorded_pgsm24_cut.txt":                {recorded: "6fcefc1d43b6a4a5", pgsm: "92376b11913f41ca", pgsmCut: "92376b11913f41ca"},
		"recorded_pgsm24_cut_long_literal.txt":   {recorded: "08644e5ad36d797f", pgsm: "265eb5b763a91b18", pgsmCut: "265eb5b763a91b18"},
		"recorded_pgsm24_cut_longer_literal.txt": {recorded: "06463ede35ee72d2", pgsm: "265eb5b763a91b18", pgsmCut: "265eb5b763a91b18"},
		"recorded_pgsm24_cut_short_literal.txt":  {recorded: "41216d20816842a8", pgsm: "265eb5b763a91b18", pgsmCut: "265eb5b763a91b18"},
		"recorded_pgsm24_index_only.txt":         {recorded: "2ecc7f63c392b86b", pgsm: "2ecc7f63c392b86b", pgsmCut: "0f13baa4489c1fd1"},
		"recorded_pgsm24_subplan.txt":            {recorded: "de55748ac299107f", pgsm: "de55748ac299107f", pgsmCut: "bc2bd3cd32d80322"},
	}

	files, err := filepath.Glob(filepath.Join("testdata", "query_plan", "*"))
	require.NoError(t, err)
	got := make(map[string]fingerprints)
	for _, path := range files {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		name := filepath.Base(path)
		if strings.HasSuffix(name, ".json") {
			plan, err := parseExplainJSON(data)
			require.NoError(t, err, name)
			sum := sha256.Sum256([]byte(renderPlanText(plan.root)))
			got[name] = fingerprints{
				generic:        planFingerprint(planRows(plan.root)),
				renderedSHA256: fmt.Sprintf("%x", sum[:8]),
			}
			continue
		}
		text := string(data)
		got[name] = fingerprints{
			recorded: planFingerprint(parseTextPlan(text)),
			pgsm:     planFingerprint(parseTextPlan(pgsmFingerprintText(text, false))),
			pgsmCut:  planFingerprint(parseTextPlan(pgsmFingerprintText(text, true))),
		}
	}
	assert.Equal(t, want, got)
}
