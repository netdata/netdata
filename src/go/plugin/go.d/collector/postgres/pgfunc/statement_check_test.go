// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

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
		want statementCheck
	}{
		// Read statements.
		"select": {
			text: "SELECT id FROM app.orders WHERE status = $1",
			want: statementCheck{
				text:    "SELECT id FROM app.orders WHERE status = $1",
				command: "SELECT",
			},
		},
		"lower case": {
			text: "select 1",
			want: statementCheck{
				text:    "select 1",
				command: "SELECT",
			},
		},
		"leading comment and parentheses": {
			text: "/* app:orders */ ((SELECT 1) UNION (SELECT 2))",
			want: statementCheck{
				text:    "/* app:orders */ ((SELECT 1) UNION (SELECT 2))",
				command: "SELECT",
			},
		},
		"values": {
			text: "VALUES ($1), ($2)",
			want: statementCheck{
				text:    "VALUES ($1), ($2)",
				command: "VALUES",
			},
		},
		"table": {
			text: "TABLE app.orders",
			want: statementCheck{
				text:    "TABLE app.orders",
				command: "TABLE",
			},
		},
		"read-only with": {
			text: "WITH RECURSIVE t(n) AS (SELECT $1 UNION ALL SELECT n + $2 FROM t) SELECT * FROM t",
			want: statementCheck{
				text:    "WITH RECURSIVE t(n) AS (SELECT $1 UNION ALL SELECT n + $2 FROM t) SELECT * FROM t",
				command: "WITH",
			},
		},
		"into as a target label or field": {
			text: "SELECT t.into AS into FROM (SELECT 1 AS into) AS t",
			want: statementCheck{text: "SELECT t.into AS into FROM (SELECT 1 AS into) AS t", command: "SELECT"},
		},
		"into as an XML element name": {
			text: "SELECT xmlelement(NAME into), xmlpi(NAME into, 'text')",
			want: statementCheck{text: "SELECT xmlelement(NAME into), xmlpi(NAME into, 'text')", command: "SELECT"},
		},
		"select into after a field named into": {
			text: "SELECT t.into INTO subtotal FROM t",
			want: statementCheck{text: "SELECT t.into INTO subtotal FROM t", command: "SELECT", refusal: refusalCreatesTable},
		},
		"cycle mark with a qualified type name": {
			text: "WITH RECURSIVE t(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM t WHERE n<3) CYCLE n SET flag TO app.using 'Y' DEFAULT app.using 'N' USING path SELECT * FROM t",
			want: statementCheck{text: "WITH RECURSIVE t(n) AS (VALUES (1) UNION ALL SELECT n+1 FROM t WHERE n<3) CYCLE n SET flag TO app.using 'Y' DEFAULT app.using 'N' USING path SELECT * FROM t", command: "WITH"},
		},
		"trailing semicolon is dropped": {
			text: "  SELECT 1 -- note\n ; -- done",
			want: statementCheck{
				text:    "  SELECT 1 -- note\n ",
				command: "SELECT",
			},
		},
		"keywords inside literals, identifiers and comments": {
			text: `SELECT 'x; DELETE FROM t', "update", $$; INSERT$$, $q$INTO$q$, E'\'; UPDATE t' /* MERGE; */ -- INTO
FROM t`,
			want: statementCheck{
				text: `SELECT 'x; DELETE FROM t', "update", $$; INSERT$$, $q$INTO$q$, E'\'; UPDATE t' /* MERGE; */ -- INTO
FROM t`,
				command: "SELECT",
			},
		},
		"doubled quotes": {
			text: `SELECT 'it''s; fine', "a""b;c" FROM t`,
			want: statementCheck{
				text:    `SELECT 'it''s; fine', "a""b;c" FROM t`,
				command: "SELECT",
			},
		},
		"nested block comment": {
			text: "SELECT /* outer /* inner; DELETE */ still comment; */ 1",
			want: statementCheck{
				text:    "SELECT /* outer /* inner; DELETE */ still comment; */ 1",
				command: "SELECT",
			},
		},
		"dollar inside identifier is not a quote": {
			text: "SELECT a$b$c FROM t$x",
			want: statementCheck{
				text:    "SELECT a$b$c FROM t$x",
				command: "SELECT",
			},
		},
		"squashed constant list": {
			text: "SELECT * FROM t WHERE id IN ($1 /*, ... */)",
			want: statementCheck{
				text:         "SELECT * FROM t WHERE id IN ($1 /*, ... */)",
				command:      "SELECT",
				squashedList: true,
			},
		},
		"numeric literals with exponent, fraction and radix stay numbers": {
			text: "SELECT 1e+10, 1.5e-3, .5, 0x1F, 1_000 FROM t WHERE x > 2E3",
			want: statementCheck{
				text:    "SELECT 1e+10, 1.5e-3, .5, 0x1F, 1_000 FROM t WHERE x > 2E3",
				command: "SELECT",
			},
		},

		"columns named after modifying keywords": {
			text: "SELECT insert, update, delete, merge FROM t",
			want: statementCheck{
				text:    "SELECT insert, update, delete, merge FROM t",
				command: "SELECT",
			},
		},
		"with keyword identifiers": {
			text: "WITH update(delete) AS NOT MATERIALIZED (SELECT 1), merge(insert) AS (TABLE update) SELECT insert FROM merge",
			want: statementCheck{
				text:    "WITH update(delete) AS NOT MATERIALIZED (SELECT 1), merge(insert) AS (TABLE update) SELECT insert FROM merge",
				command: "WITH",
			},
		},
		"recursive is a cte name": {
			text: "WITH recursive(update) AS (SELECT 1) SELECT update FROM recursive",
			want: statementCheck{
				text:    "WITH recursive(update) AS (SELECT 1) SELECT update FROM recursive",
				command: "WITH",
			},
		},
		"with unicode identifiers": {
			text: `WITH U&"update" UESCAPE '!' (U&"delete") AS (SELECT 1) SELECT delete FROM update`,
			want: statementCheck{
				text:    `WITH U&"update" UESCAPE '!' (U&"delete") AS (SELECT 1) SELECT delete FROM update`,
				command: "WITH",
			},
		},
		"nested with": {
			text: "SELECT * FROM (WITH update(delete) AS ((SELECT 1)) SELECT delete FROM update) q",
			want: statementCheck{
				text:    "SELECT * FROM (WITH update(delete) AS ((SELECT 1)) SELECT delete FROM update) q",
				command: "SELECT",
			},
		},
		"recursive with search and cycle": {
			text: "WITH RECURSIVE tree(update) AS (SELECT 1 UNION ALL SELECT update + 1 FROM tree WHERE update < 3) " +
				"SEARCH DEPTH FIRST BY update SET delete CYCLE update SET merge USING insert SELECT insert FROM tree",
			want: statementCheck{
				text: "WITH RECURSIVE tree(update) AS (SELECT 1 UNION ALL SELECT update + 1 FROM tree WHERE update < 3) " +
					"SEARCH DEPTH FIRST BY update SET delete CYCLE update SET merge USING insert SELECT insert FROM tree",
				command: "WITH",
			},
		},
		"recursive with typed cycle values": {
			text: "WITH RECURSIVE tree(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM tree WHERE id < 3) " +
				"CYCLE id SET is_cycle TO character(1) 'Y' DEFAULT character(1) 'N' USING path SELECT id FROM tree",
			want: statementCheck{
				text: "WITH RECURSIVE tree(id) AS (SELECT 1 UNION ALL SELECT id + 1 FROM tree WHERE id < 3) " +
					"CYCLE id SET is_cycle TO character(1) 'Y' DEFAULT character(1) 'N' USING path SELECT id FROM tree",
				command: "WITH",
			},
		},

		// Data-modifying statements.
		"update": {
			text: "UPDATE t SET a = $1",
			want: statementCheck{
				text:    "UPDATE t SET a = $1",
				command: "UPDATE",
				refusal: refusalModifiesData,
			},
		},
		"insert in parentheses": {
			text: "(INSERT INTO t VALUES ($1))",
			want: statementCheck{
				text:    "(INSERT INTO t VALUES ($1))",
				command: "INSERT",
				refusal: refusalModifiesData,
			},
		},
		"merge": {
			text: "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
			want: statementCheck{
				text:    "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
				command: "MERGE",
				refusal: refusalModifiesData,
			},
		},
		"data-modifying with": {
			text: "WITH d AS (DELETE FROM t WHERE id = $1 RETURNING *) SELECT * FROM d",
			want: statementCheck{
				text:    "WITH d AS (DELETE FROM t WHERE id = $1 RETURNING *) SELECT * FROM d",
				command: "WITH",
				refusal: refusalModifiesData,
			},
		},
		"data-modifying with after a comment that hides a quote": {
			text: "WITH d AS (/* ' */ UPDATE t SET a = $1 RETURNING *) SELECT * FROM d",
			want: statementCheck{
				text:    "WITH d AS (/* ' */ UPDATE t SET a = $1 RETURNING *) SELECT * FROM d",
				command: "WITH",
				refusal: refusalModifiesData,
			},
		},
		"data-modifying with after a line comment ended by a carriage return": {
			text: "WITH d AS ( --c\r DELETE FROM t RETURNING *) SELECT * FROM d",
			want: statementCheck{
				text:    "WITH d AS ( --c\r DELETE FROM t RETURNING *) SELECT * FROM d",
				command: "WITH",
				refusal: refusalModifiesData,
			},
		},
		"select into after a line comment ended by a carriage return": {
			text: "SELECT 1 --c\r INTO t2",
			want: statementCheck{
				text:    "SELECT 1 --c\r INTO t2",
				command: "SELECT",
				refusal: refusalCreatesTable,
			},
		},
		"standard string does not treat backslash as an escape": {
			text: `SELECT 'a\'; DELETE FROM t`,
			want: statementCheck{
				text:    `SELECT 'a\'; DELETE FROM t`,
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},
		"escape string continued after a newline": {
			text: "SELECT E'x'\n'\\' ' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT E'x'\n'\\' ' ; DELETE FROM t; --'",
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},
		"escape string continued after a comment and a newline": {
			text: "SELECT E'x' -- note\n  '\\' ' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT E'x' -- note\n  '\\' ' ; DELETE FROM t; --'",
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},
		"no string continuation without a newline": {
			text: "SELECT E'x' '\\' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT E'x' '\\' ; DELETE FROM t; --'",
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},
		"dollar quote right after a number": {
			text: "SELECT 1$a$ ' $a$; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT 1$a$ ' $a$; DELETE FROM t; --'",
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},

		// Row locks and table creation.
		"for update": {
			text: "SELECT * FROM t WHERE id = $1 FOR UPDATE SKIP LOCKED",
			want: statementCheck{
				text:    "SELECT * FROM t WHERE id = $1 FOR UPDATE SKIP LOCKED",
				command: "SELECT",
				refusal: refusalLocksRows,
			},
		},
		"for no key update": {
			text: "SELECT * FROM t FOR NO KEY UPDATE",
			want: statementCheck{
				text:    "SELECT * FROM t FOR NO KEY UPDATE",
				command: "SELECT",
				refusal: refusalLocksRows,
			},
		},
		"for key share": {
			text: "SELECT * FROM t FOR KEY SHARE",
			want: statementCheck{
				text:    "SELECT * FROM t FOR KEY SHARE",
				command: "SELECT",
				refusal: refusalLocksRows,
			},
		},
		"identifier glued to a number is unreadable": {
			// PostgreSQL before 15 lexes "1FOR" as 1 then FOR; the gate must not read it as one number
			// token and so miss the FOR SHARE. It is not a valid literal, so the text is not explained.
			text: "SELECT * FROM t LIMIT 1FOR SHARE",
			want: statementCheck{
				text:    "SELECT * FROM t LIMIT 1FOR SHARE",
				refusal: refusalUnreadable,
			},
		},
		"select into": {
			text: "SELECT * INTO new_t FROM t",
			want: statementCheck{
				text:    "SELECT * INTO new_t FROM t",
				command: "SELECT",
				refusal: refusalCreatesTable,
			},
		},

		// Several statements.
		"two statements": {
			text: "SELECT 1; SELECT 2",
			want: statementCheck{
				text:    "SELECT 1; SELECT 2",
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},
		"statement after a semicolon": {
			text: "SELECT 1; DROP TABLE t",
			want: statementCheck{
				text:    "SELECT 1; DROP TABLE t",
				command: "SELECT",
				refusal: refusalMultiple,
			},
		},

		// Utility and unknown statements.
		"create role": {
			text: "CREATE ROLE r PASSWORD 'secret'",
			want: statementCheck{
				text:    "CREATE ROLE r PASSWORD 'secret'",
				command: "CREATE",
				refusal: refusalNotRead,
			},
		},
		"explain": {
			text: "EXPLAIN SELECT 1",
			want: statementCheck{
				text:    "EXPLAIN SELECT 1",
				command: "EXPLAIN",
				refusal: refusalNotRead,
			},
		},
		"copy query": {
			text: "COPY (SELECT 1) TO STDOUT",
			want: statementCheck{
				text:    "COPY (SELECT 1) TO STDOUT",
				command: "COPY",
				refusal: refusalNotRead,
			},
		},
		"insufficient privilege text": {
			text: "<insufficient privilege>",
			want: statementCheck{
				text:    "<insufficient privilege>",
				refusal: refusalNotRead,
			},
		},
		"empty": {
			text: "  -- nothing",
			want: statementCheck{
				text:    "  -- nothing",
				refusal: refusalNotRead,
			},
		},

		// Unreadable text.
		"unterminated string": {
			text: "SELECT 'abc",
			want: statementCheck{
				text:    "SELECT 'abc",
				refusal: refusalUnreadable,
			},
		},
		"unterminated escape string": {
			text: `SELECT E'abc\'`,
			want: statementCheck{
				text:    `SELECT E'abc\'`,
				refusal: refusalUnreadable,
			},
		},
		"unterminated dollar quote": {
			text: "SELECT $q$abc$x$",
			want: statementCheck{
				text:    "SELECT $q$abc$x$",
				refusal: refusalUnreadable,
			},
		},
		"unterminated nested comment": {
			text: "SELECT /* a /* b */ 1",
			want: statementCheck{
				text:    "SELECT /* a /* b */ 1",
				refusal: refusalUnreadable,
			},
		},
		"quote right after a number": {
			text: "SELECT 1E'\\' ' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT 1E'\\' ' ; DELETE FROM t; --'",
				refusal: refusalUnreadable,
			},
		},
		"unterminated quoted identifier": {
			text: `SELECT "abc FROM t`,
			want: statementCheck{
				text:    `SELECT "abc FROM t`,
				refusal: refusalUnreadable,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := checkFullStatement(context.Background(), tc.text)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCheckStatementFunctionForArgument(t *testing.T) {
	tests := map[string]struct {
		text    string
		refusal statementRefusal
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
			refusal: refusalLocksRows,
		},
		"lock after function": {
			text:    "SELECT substring(note FROM 1 FOR update) FROM readings FOR SHARE",
			refusal: refusalLocksRows,
		},
		"lock in sibling subquery": {
			text:    "SELECT substring('sample' FROM 1 FOR 2), (SELECT note FROM readings FOR KEY SHARE)",
			refusal: refusalLocksRows,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := checkFullStatement(context.Background(), tc.text)
			require.NoError(t, err)
			assert.Equal(t, statementCheck{text: tc.text, command: "SELECT", refusal: tc.refusal}, got)

			command, refusal, err := checkStatementPrefix(context.Background(), tc.text+" ")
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
		refusal statementRefusal
	}{
		"complete leading read command": {"SELECT ", "SELECT", refusalNone},
		"unknown word stays private":    {"identifier argument", "", refusalNotRead},
		"word at cutoff":                {"UPDATE", "", refusalNone},
		"complete modifying command":    {"UPDATE t", "UPDATE", refusalModifiesData},
		"cut quoted text":               {"SELECT 'text", "SELECT", refusalNone},
		"cut comment after semicolon":   {"SELECT 1; /", "SELECT", refusalNone},
		"more than one statement":       {"SELECT 1; SELECT 2", "SELECT", refusalMultiple},
		"cut locking clause":            {"SELECT * FROM t FOR UPDATE", "SELECT", refusalNone},
		"complete locking clause":       {"SELECT * FROM t FOR UPDATE ", "SELECT", refusalLocksRows},
		"cut with clause":               {"WITH t AS (SELECT 1)", "WITH", refusalNone},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			command, refusal, err := checkStatementPrefix(context.Background(), tc.text)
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
			_, err := checkFullStatement(scanCtx, text)
			require.ErrorIs(t, err, context.Canceled)
		})
	}

	t.Run("a definitive refusal leaves the rest unread", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		scanCtx := &statementCancellationContext{Context: ctx, cancel: cancel, remainingChecks: 3}
		check, err := checkFullStatement(scanCtx, "UPDATE t SET a = 1 /* "+long+" */")
		require.NoError(t, err)
		assert.Equal(t, refusalModifiesData, check.refusal)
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
