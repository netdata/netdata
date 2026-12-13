// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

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
