// SPDX-License-Identifier: GPL-3.0-or-later

package sqlcheck

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckStatement(t *testing.T) {
	tests := map[string]struct {
		text string
		want Result
	}{
		// Read statements.
		"select": {
			text: "SELECT id FROM app.orders WHERE status = $1",
			want: Result{
				Text:    "SELECT id FROM app.orders WHERE status = $1",
				Command: "SELECT",
			},
		},
		"lower case": {
			text: "select 1",
			want: Result{
				Text:    "select 1",
				Command: "SELECT",
			},
		},
		"leading comment and parentheses": {
			text: "/* app:orders */ ((SELECT 1) UNION (SELECT 2))",
			want: Result{
				Text:    "/* app:orders */ ((SELECT 1) UNION (SELECT 2))",
				Command: "SELECT",
			},
		},
		"values": {
			text: "VALUES ($1), ($2)",
			want: Result{
				Text:    "VALUES ($1), ($2)",
				Command: "VALUES",
			},
		},
		"table": {
			text: "TABLE app.orders",
			want: Result{
				Text:    "TABLE app.orders",
				Command: "TABLE",
			},
		},
		"read-only with": {
			text: "WITH RECURSIVE t(n) AS (SELECT $1 UNION ALL SELECT n + $2 FROM t) SELECT * FROM t",
			want: Result{
				Text:    "WITH RECURSIVE t(n) AS (SELECT $1 UNION ALL SELECT n + $2 FROM t) SELECT * FROM t",
				Command: "WITH",
			},
		},
		"into as a target label or field": {
			text: "SELECT t.into AS into FROM (SELECT 1 AS into) AS t",
			want: Result{Text: "SELECT t.into AS into FROM (SELECT 1 AS into) AS t", Command: "SELECT"},
		},
		"into as an XML element name": {
			text: "SELECT xmlelement(NAME into), xmlpi(NAME into, 'text')",
			want: Result{Text: "SELECT xmlelement(NAME into), xmlpi(NAME into, 'text')", Command: "SELECT"},
		},
		"select into after a field named into": {
			text: "SELECT t.into INTO subtotal FROM t",
			want: Result{Text: "SELECT t.into INTO subtotal FROM t", Command: "SELECT", Refusal: RefusalCreatesTable},
		},
		"cycle mark with a qualified type name": {
			text: "WITH RECURSIVE t(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM t WHERE n<3) CYCLE n SET flag TO app.using 'Y' DEFAULT app.using 'N' USING path SELECT * FROM t",
			want: Result{Text: "WITH RECURSIVE t(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM t WHERE n<3) CYCLE n SET flag TO app.using 'Y' DEFAULT app.using 'N' USING path SELECT * FROM t", Command: "WITH"},
		},
		"trailing semicolon is dropped": {
			text: "  SELECT 1 -- note\n ; -- done",
			want: Result{
				Text:    "  SELECT 1 -- note\n ",
				Command: "SELECT",
			},
		},
		"keywords inside literals, identifiers and comments": {
			text: `SELECT 'x; DELETE FROM t', "update", $$; INSERT$$, $q$INTO$q$, E'\'; UPDATE t' /* MERGE; */ -- INTO
FROM t`,
			want: Result{
				Text: `SELECT 'x; DELETE FROM t', "update", $$; INSERT$$, $q$INTO$q$, E'\'; UPDATE t' /* MERGE; */ -- INTO
FROM t`,
				Command: "SELECT",
			},
		},
		"doubled quotes": {
			text: `SELECT 'it''s; fine', "a""b;c" FROM t`,
			want: Result{
				Text:    `SELECT 'it''s; fine', "a""b;c" FROM t`,
				Command: "SELECT",
			},
		},
		"nested block comment": {
			text: "SELECT /* outer /* inner; DELETE */ still comment; */ 1",
			want: Result{
				Text:    "SELECT /* outer /* inner; DELETE */ still comment; */ 1",
				Command: "SELECT",
			},
		},
		"dollar inside identifier is not a quote": {
			text: "SELECT a$b$c FROM t$x",
			want: Result{
				Text:    "SELECT a$b$c FROM t$x",
				Command: "SELECT",
			},
		},
		"squashed constant list": {
			text: "SELECT * FROM t WHERE id IN ($1 /*, ... */)",
			want: Result{
				Text:         "SELECT * FROM t WHERE id IN ($1 /*, ... */)",
				Command:      "SELECT",
				SquashedList: true,
			},
		},
		"numeric literals with exponent, fraction and radix stay numbers": {
			text: "SELECT 1e+10, 1.5e-3, .5, 0x1F, 1_000 FROM t WHERE x > 2E3",
			want: Result{
				Text:    "SELECT 1e+10, 1.5e-3, .5, 0x1F, 1_000 FROM t WHERE x > 2E3",
				Command: "SELECT",
			},
		},

		"columns named after modifying keywords": {
			text: "SELECT insert, update, delete, merge FROM t",
			want: Result{
				Text:    "SELECT insert, update, delete, merge FROM t",
				Command: "SELECT",
			},
		},
		"with keyword identifiers": {
			text: "WITH update(delete) AS NOT MATERIALIZED (SELECT 1), merge(insert) AS (TABLE update) SELECT insert FROM merge",
			want: Result{
				Text:    "WITH update(delete) AS NOT MATERIALIZED (SELECT 1), merge(insert) AS (TABLE update) SELECT insert FROM merge",
				Command: "WITH",
			},
		},
		"recursive is a cte name": {
			text: "WITH recursive(update) AS (SELECT 1) SELECT update FROM recursive",
			want: Result{
				Text:    "WITH recursive(update) AS (SELECT 1) SELECT update FROM recursive",
				Command: "WITH",
			},
		},
		"with unicode identifiers": {
			text: `WITH U&"update" UESCAPE '!' (U&"delete") AS (SELECT 1) SELECT delete FROM update`,
			want: Result{
				Text:    `WITH U&"update" UESCAPE '!' (U&"delete") AS (SELECT 1) SELECT delete FROM update`,
				Command: "WITH",
			},
		},
		"nested with": {
			text: "SELECT * FROM (WITH update(delete) AS ((SELECT 1)) SELECT delete FROM update) q",
			want: Result{
				Text:    "SELECT * FROM (WITH update(delete) AS ((SELECT 1)) SELECT delete FROM update) q",
				Command: "SELECT",
			},
		},
		"recursive with search and cycle": {
			text: "WITH RECURSIVE tree(update) AS (SELECT 1 UNION ALL SELECT update + 1 FROM tree WHERE update < 3) " +
				"SEARCH DEPTH FIRST BY update SET delete CYCLE update SET merge USING insert SELECT insert FROM tree",
			want: Result{
				Text: "WITH RECURSIVE tree(update) AS (SELECT 1 UNION ALL SELECT update + 1 FROM tree WHERE update < 3) " +
					"SEARCH DEPTH FIRST BY update SET delete CYCLE update SET merge USING insert SELECT insert FROM tree",
				Command: "WITH",
			},
		},
		"recursive with typed cycle values": {
			text: "WITH RECURSIVE tree(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM tree WHERE id < 3) " +
				"CYCLE id SET is_cycle TO character(1) 'Y' DEFAULT character(1) 'N' USING path SELECT id FROM tree",
			want: Result{
				Text: "WITH RECURSIVE tree(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM tree WHERE id < 3) " +
					"CYCLE id SET is_cycle TO character(1) 'Y' DEFAULT character(1) 'N' USING path SELECT id FROM tree",
				Command: "WITH",
			},
		},

		// Data-modifying statements.
		"update": {
			text: "UPDATE t SET a = $1",
			want: Result{
				Text:    "UPDATE t SET a = $1",
				Command: "UPDATE",
				Refusal: RefusalModifiesData,
			},
		},
		"insert in parentheses": {
			text: "(INSERT INTO t VALUES ($1))",
			want: Result{
				Text:    "(INSERT INTO t VALUES ($1))",
				Command: "INSERT",
				Refusal: RefusalModifiesData,
			},
		},
		"merge": {
			text: "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
			want: Result{
				Text:    "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
				Command: "MERGE",
				Refusal: RefusalModifiesData,
			},
		},
		"data-modifying with": {
			text: "WITH d AS (DELETE FROM t WHERE id = $1 RETURNING *) SELECT * FROM d",
			want: Result{
				Text:    "WITH d AS (DELETE FROM t WHERE id = $1 RETURNING *) SELECT * FROM d",
				Command: "WITH",
				Refusal: RefusalModifiesData,
			},
		},
		"data-modifying with after a comment that hides a quote": {
			text: "WITH d AS (/* ' */ UPDATE t SET a = $1 RETURNING *) SELECT * FROM d",
			want: Result{
				Text:    "WITH d AS (/* ' */ UPDATE t SET a = $1 RETURNING *) SELECT * FROM d",
				Command: "WITH",
				Refusal: RefusalModifiesData,
			},
		},
		"data-modifying with after a line comment ended by a carriage return": {
			text: "WITH d AS ( --c\r DELETE FROM t RETURNING *) SELECT * FROM d",
			want: Result{
				Text:    "WITH d AS ( --c\r DELETE FROM t RETURNING *) SELECT * FROM d",
				Command: "WITH",
				Refusal: RefusalModifiesData,
			},
		},
		"select into after a line comment ended by a carriage return": {
			text: "SELECT 1 --c\r INTO t2",
			want: Result{
				Text:    "SELECT 1 --c\r INTO t2",
				Command: "SELECT",
				Refusal: RefusalCreatesTable,
			},
		},
		"standard string does not treat backslash as an escape": {
			text: `SELECT 'a\'; DELETE FROM t`,
			want: Result{
				Text:    `SELECT 'a\'; DELETE FROM t`,
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},
		"escape string continued after a newline": {
			text: "SELECT E'x'\n'\\' ' ; DELETE FROM t; --'",
			want: Result{
				Text:    "SELECT E'x'\n'\\' ' ; DELETE FROM t; --'",
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},
		"escape string continued after a comment and a newline": {
			text: "SELECT E'x' -- note\n  '\\' ' ; DELETE FROM t; --'",
			want: Result{
				Text:    "SELECT E'x' -- note\n  '\\' ' ; DELETE FROM t; --'",
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},
		"no string continuation without a newline": {
			text: "SELECT E'x' '\\' ; DELETE FROM t; --'",
			want: Result{
				Text:    "SELECT E'x' '\\' ; DELETE FROM t; --'",
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},
		"dollar quote right after a number": {
			text: "SELECT 1$a$ ' $a$; DELETE FROM t; --'",
			want: Result{
				Text:    "SELECT 1$a$ ' $a$; DELETE FROM t; --'",
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},

		// Row locks and table creation.
		"for update": {
			text: "SELECT * FROM t WHERE id = $1 FOR UPDATE SKIP LOCKED",
			want: Result{
				Text:    "SELECT * FROM t WHERE id = $1 FOR UPDATE SKIP LOCKED",
				Command: "SELECT",
				Refusal: RefusalLocksRows,
			},
		},
		"for no key update": {
			text: "SELECT * FROM t FOR NO KEY UPDATE",
			want: Result{
				Text:    "SELECT * FROM t FOR NO KEY UPDATE",
				Command: "SELECT",
				Refusal: RefusalLocksRows,
			},
		},
		"for key share": {
			text: "SELECT * FROM t FOR KEY SHARE",
			want: Result{
				Text:    "SELECT * FROM t FOR KEY SHARE",
				Command: "SELECT",
				Refusal: RefusalLocksRows,
			},
		},
		"identifier glued to a number is unreadable": {
			// PostgreSQL before 15 lexes "1FOR" as 1 then FOR; the gate must not read it as one number
			// token and so miss the FOR SHARE. It is not a valid literal, so the text is not explained.
			text: "SELECT * FROM t LIMIT 1FOR SHARE",
			want: Result{
				Text:    "SELECT * FROM t LIMIT 1FOR SHARE",
				Refusal: RefusalUnreadable,
			},
		},
		"select into": {
			text: "SELECT * INTO new_t FROM t",
			want: Result{
				Text:    "SELECT * INTO new_t FROM t",
				Command: "SELECT",
				Refusal: RefusalCreatesTable,
			},
		},

		// Several statements.
		"two statements": {
			text: "SELECT 1; SELECT 2",
			want: Result{
				Text:    "SELECT 1; SELECT 2",
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},
		"statement after a semicolon": {
			text: "SELECT 1; DROP TABLE t",
			want: Result{
				Text:    "SELECT 1; DROP TABLE t",
				Command: "SELECT",
				Refusal: RefusalMultiple,
			},
		},

		// Utility and unknown statements.
		"create role": {
			text: "CREATE ROLE r PASSWORD 'secret'",
			want: Result{
				Text:    "CREATE ROLE r PASSWORD 'secret'",
				Command: "CREATE",
				Refusal: RefusalNotRead,
			},
		},
		"explain": {
			text: "EXPLAIN SELECT 1",
			want: Result{
				Text:    "EXPLAIN SELECT 1",
				Command: "EXPLAIN",
				Refusal: RefusalNotRead,
			},
		},
		"copy query": {
			text: "COPY (SELECT 1) TO STDOUT",
			want: Result{
				Text:    "COPY (SELECT 1) TO STDOUT",
				Command: "COPY",
				Refusal: RefusalNotRead,
			},
		},
		"insufficient privilege text": {
			text: "<insufficient privilege>",
			want: Result{
				Text:    "<insufficient privilege>",
				Refusal: RefusalNotRead,
			},
		},
		"empty": {
			text: "  -- nothing",
			want: Result{
				Text:    "  -- nothing",
				Refusal: RefusalNotRead,
			},
		},

		// Unreadable text.
		"unterminated string": {
			text: "SELECT 'abc",
			want: Result{
				Text:    "SELECT 'abc",
				Refusal: RefusalUnreadable,
			},
		},
		"unterminated escape string": {
			text: `SELECT E'abc\'`,
			want: Result{
				Text:    `SELECT E'abc\'`,
				Refusal: RefusalUnreadable,
			},
		},
		"unterminated dollar quote": {
			text: "SELECT $q$abc$x$",
			want: Result{
				Text:    "SELECT $q$abc$x$",
				Refusal: RefusalUnreadable,
			},
		},
		"unterminated nested comment": {
			text: "SELECT /* a /* b */ 1",
			want: Result{
				Text:    "SELECT /* a /* b */ 1",
				Refusal: RefusalUnreadable,
			},
		},
		"quote right after a number": {
			text: "SELECT 1E'\\' ' ; DELETE FROM t; --'",
			want: Result{
				Text:    "SELECT 1E'\\' ' ; DELETE FROM t; --'",
				Refusal: RefusalUnreadable,
			},
		},
		"unterminated quoted identifier": {
			text: `SELECT "abc FROM t`,
			want: Result{
				Text:    `SELECT "abc FROM t`,
				Refusal: RefusalUnreadable,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Check(context.Background(), tc.text)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCheckStatementFunctionForArgument(t *testing.T) {
	tests := map[string]struct {
		text    string
		refusal Refusal
	}{
		"substring length": {
			text: "SELECT substring(note FROM 1 FOR update) FROM readings",
		},
		"overlay length": {
			text: "SELECT overlay(note PLACING 'x' FROM 1 FOR share) FROM readings",
		},
		"nested function lengths": {
			text: "SELECT substring(overlay(note PLACING 'x' FROM 1 FOR share) FROM 1 FOR update) FROM readings",
		},
		"lock in subquery argument": {
			text:    "SELECT substring((SELECT note FROM readings FOR UPDATE) FROM 1 FOR 2)",
			refusal: RefusalLocksRows,
		},
		"lock after function": {
			text:    "SELECT substring(note FROM 1 FOR update) FROM readings FOR SHARE",
			refusal: RefusalLocksRows,
		},
		"lock in sibling subquery": {
			text:    "SELECT substring('sample' FROM 1 FOR 2), (SELECT note FROM readings FOR KEY SHARE)",
			refusal: RefusalLocksRows,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Check(context.Background(), tc.text)
			require.NoError(t, err)
			assert.Equal(t, Result{Text: tc.text, Command: "SELECT", Refusal: tc.refusal}, got)

			command, refusal, err := CheckPrefix(context.Background(), tc.text+" ")
			require.NoError(t, err)
			assert.Equal(t, "SELECT", command)
			assert.Equal(t, tc.refusal, refusal)
		})
	}
}

func TestCheckStatementPrefix(t *testing.T) {
	tests := map[string]struct {
		text    string
		command string
		refusal Refusal
	}{
		"complete leading read command": {"SELECT ", "SELECT", RefusalNone},
		"unknown word stays private":    {"identifier argument", "", RefusalNotRead},
		"word at cutoff":                {"UPDATE", "", RefusalNone},
		"complete modifying command":    {"UPDATE t", "UPDATE", RefusalModifiesData},
		"cut quoted text":               {"SELECT 'text", "SELECT", RefusalNone},
		"cut comment after semicolon":   {"SELECT 1; /", "SELECT", RefusalNone},
		"more than one statement":       {"SELECT 1; SELECT 2", "SELECT", RefusalMultiple},
		"cut locking clause":            {"SELECT * FROM t FOR UPDATE", "SELECT", RefusalNone},
		"complete locking clause":       {"SELECT * FROM t FOR UPDATE ", "SELECT", RefusalLocksRows},
		"cut with clause":               {"WITH t AS (SELECT 1)", "WITH", RefusalNone},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			command, refusal, err := CheckPrefix(context.Background(), tc.text)
			require.NoError(t, err)
			assert.Equal(t, tc.command, command)
			assert.Equal(t, tc.refusal, refusal)
		})
	}
}

func TestCheckStatementCancellation(t *testing.T) {
	long := strings.Repeat("a", statementScanCheckInterval*4)
	continued := strings.Repeat(" ", statementScanCheckInterval*4)
	for name, text := range map[string]string{
		"identifier":          "SELECT " + long,
		"number":              "SELECT " + strings.Repeat("1", len(long)),
		"string":              "SELECT '" + long + "'",
		"dollar tag":          "SELECT $" + long + "$value$" + long + "$",
		"dollar body":         "SELECT $$" + long + "$$",
		"block comment":       "SELECT /* " + long + " */ 1",
		"line comment":        "SELECT -- " + long + "\n1",
		"string continuation": "SELECT 'left'\n" + continued + "'right'",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			scanCtx := &statementCancellationContext{Context: ctx, cancel: cancel, remainingChecks: 3}
			_, err := Check(scanCtx, text)
			require.ErrorIs(t, err, context.Canceled)
		})
	}

	t.Run("a definitive refusal leaves the rest unread", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		scanCtx := &statementCancellationContext{Context: ctx, cancel: cancel, remainingChecks: 3}
		check, err := Check(scanCtx, "UPDATE t SET a = 1 /* "+long+" */")
		require.NoError(t, err)
		assert.Equal(t, RefusalModifiesData, check.Refusal)
	})
}

type statementCancellationContext struct {
	context.Context
	cancel          context.CancelFunc
	remainingChecks int
}

func (c *statementCancellationContext) Err() error {
	c.remainingChecks--
	if c.remainingChecks == 0 {
		c.cancel()
	}
	return c.Context.Err()
}
