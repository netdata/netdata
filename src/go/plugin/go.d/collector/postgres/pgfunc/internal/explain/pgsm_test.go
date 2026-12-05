// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPgsmFingerprintText_AliasLength(t *testing.T) {
	text := readPlanFixture(t, "recorded_pgsm24_cte_initplan.txt")
	longAlias := strings.Replace(text, "p3_orders p3_orders_1\n", "p3_orders "+strings.Repeat("x", 63)+"\n", 1)
	assert.Equal(t, pgsmFingerprint(text), pgsmFingerprint(longAlias))

	// A longer alias cannot push a following scan out of pg_stat_monitor's normalized prefix.
	const head = "Nested Loop\n  ->  Function Scan on "
	tail := "\n  ->  Seq Scan on items\n        Filter: (" + strings.Repeat("flag OR ", 52) + "other_flag)"
	short := head + "f" + tail
	long := head + strings.Repeat("x", 63) + tail
	require.True(t, strings.HasSuffix(PgsmFingerprintText(short, false), tail))
	require.True(t, strings.HasSuffix(PgsmFingerprintText(long, false), tail))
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
			text: readPlanFixture(t, "recorded_pgsm24_cut_short_literal.txt"),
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
			text:      readPlanFixture(t, "recorded_pgsm24_cut_"+name+"_literal.txt"),
			truncated: true,
			want:      covered,
		}
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := PgsmFingerprintText(tc.text, tc.truncated)
			if tc.want == covered {
				// The literal of the plan stays as recorded: compare the fingerprints.
				assert.Equal(t, Fingerprint(ParseText(tc.want)), Fingerprint(ParseText(got)), got)
				assert.Len(t, ParseText(got), len(ParseText(covered)))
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
		require.Less(t, len(text), PgsmPlanTextLimit, "pg_stat_monitor keeps the whole plan")
		return pgsmFingerprint(text)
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
	covered := func(outer string) string { return PgsmFingerprintText(head+outer+".k)"+tail, false) }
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
		require.Less(t, len(text), PgsmPlanTextLimit)
		covered := PgsmFingerprintText(text, false)
		require.Contains(t, covered, "Seq Scan on other x")
		return Fingerprint(ParseText(covered))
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
		short := PgsmFingerprintText(plan("events_9", "events_10", pad), false)
		long := PgsmFingerprintText(plan("events_10", "events_11", pad), false)
		require.Equal(t, Fingerprint(ParseText(short)), Fingerprint(ParseText(long)), "pad %d", pad)
	}
}
