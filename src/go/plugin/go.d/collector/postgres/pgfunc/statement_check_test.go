// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
		"trailing semicolon is dropped": {
			text: "SELECT 1 ; -- done",
			want: statementCheck{
				text:    "SELECT 1",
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

		// Data-modifying statements.
		"update": {
			text: "UPDATE t SET a = $1",
			want: statementCheck{
				text:    "UPDATE t SET a = $1",
				command: "UPDATE",
				reason:  reasonModifiesData,
			},
		},
		"insert in parentheses": {
			text: "(INSERT INTO t VALUES ($1))",
			want: statementCheck{
				text:    "(INSERT INTO t VALUES ($1))",
				command: "INSERT",
				reason:  reasonModifiesData,
			},
		},
		"merge": {
			text: "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
			want: statementCheck{
				text:    "MERGE INTO t USING s ON t.id = s.id WHEN MATCHED THEN DELETE",
				command: "MERGE",
				reason:  reasonModifiesData,
			},
		},
		"data-modifying with": {
			text: "WITH d AS (DELETE FROM t WHERE id = $1 RETURNING *) SELECT * FROM d",
			want: statementCheck{
				text:    "WITH d AS (DELETE FROM t WHERE id = $1 RETURNING *) SELECT * FROM d",
				command: "WITH",
				reason:  reasonModifiesData,
			},
		},
		"data-modifying with after a comment that hides a quote": {
			text: "WITH d AS (/* ' */ UPDATE t SET a = $1 RETURNING *) SELECT * FROM d",
			want: statementCheck{
				text:    "WITH d AS (/* ' */ UPDATE t SET a = $1 RETURNING *) SELECT * FROM d",
				command: "WITH",
				reason:  reasonModifiesData,
			},
		},
		"data-modifying with after a line comment ended by a carriage return": {
			text: "WITH d AS ( --c\r DELETE FROM t RETURNING *) SELECT * FROM d",
			want: statementCheck{
				text:    "WITH d AS ( --c\r DELETE FROM t RETURNING *) SELECT * FROM d",
				command: "WITH",
				reason:  reasonModifiesData,
			},
		},
		"select into after a line comment ended by a carriage return": {
			text: "SELECT 1 --c\r INTO t2",
			want: statementCheck{
				text:    "SELECT 1 --c\r INTO t2",
				command: "SELECT",
				reason:  reasonCreatesTable,
			},
		},
		"standard string does not treat backslash as an escape": {
			text: `SELECT 'a\'; DELETE FROM t`,
			want: statementCheck{
				text:    `SELECT 'a\'; DELETE FROM t`,
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},
		"escape string continued after a newline": {
			text: "SELECT E'x'\n'\\' ' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT E'x'\n'\\' ' ; DELETE FROM t; --'",
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},
		"escape string continued after a comment and a newline": {
			text: "SELECT E'x' -- note\n  '\\' ' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT E'x' -- note\n  '\\' ' ; DELETE FROM t; --'",
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},
		"no string continuation without a newline": {
			text: "SELECT E'x' '\\' ; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT E'x' '\\' ; DELETE FROM t; --'",
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},
		"dollar quote right after a number": {
			text: "SELECT 1$a$ ' $a$; DELETE FROM t; --'",
			want: statementCheck{
				text:    "SELECT 1$a$ ' $a$; DELETE FROM t; --'",
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},
		"column named after a keyword": {
			text: "SELECT update FROM t",
			want: statementCheck{
				text:    "SELECT update FROM t",
				command: "SELECT",
				reason:  reasonModifiesData,
			},
		},

		// Row locks and table creation.
		"for update": {
			text: "SELECT * FROM t WHERE id = $1 FOR UPDATE SKIP LOCKED",
			want: statementCheck{
				text:    "SELECT * FROM t WHERE id = $1 FOR UPDATE SKIP LOCKED",
				command: "SELECT",
				reason:  reasonLocksRows,
			},
		},
		"for no key update": {
			text: "SELECT * FROM t FOR NO KEY UPDATE",
			want: statementCheck{
				text:    "SELECT * FROM t FOR NO KEY UPDATE",
				command: "SELECT",
				reason:  reasonLocksRows,
			},
		},
		"for key share": {
			text: "SELECT * FROM t FOR KEY SHARE",
			want: statementCheck{
				text:    "SELECT * FROM t FOR KEY SHARE",
				command: "SELECT",
				reason:  reasonLocksRows,
			},
		},
		"identifier glued to a number is unreadable": {
			// PostgreSQL before 15 lexes "1FOR" as 1 then FOR; the gate must not read it as one number
			// token and so miss the FOR SHARE. It is not a valid literal, so the text is not explained.
			text: "SELECT * FROM t LIMIT 1FOR SHARE",
			want: statementCheck{
				text:   "SELECT * FROM t LIMIT 1FOR SHARE",
				reason: reasonUnreadable,
			},
		},
		"select into": {
			text: "SELECT * INTO new_t FROM t",
			want: statementCheck{
				text:    "SELECT * INTO new_t FROM t",
				command: "SELECT",
				reason:  reasonCreatesTable,
			},
		},

		// Several statements.
		"two statements": {
			text: "SELECT 1; SELECT 2",
			want: statementCheck{
				text:    "SELECT 1; SELECT 2",
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},
		"statement after a semicolon": {
			text: "SELECT 1; DROP TABLE t",
			want: statementCheck{
				text:    "SELECT 1; DROP TABLE t",
				command: "SELECT",
				reason:  reasonMultiple,
			},
		},

		// Utility and unknown statements.
		"create role": {
			text: "CREATE ROLE r PASSWORD 'secret'",
			want: statementCheck{
				text:    "CREATE ROLE r PASSWORD 'secret'",
				command: "CREATE",
				reason:  reasonNotRead,
			},
		},
		"explain": {
			text: "EXPLAIN SELECT 1",
			want: statementCheck{
				text:    "EXPLAIN SELECT 1",
				command: "EXPLAIN",
				reason:  reasonNotRead,
			},
		},
		"copy query": {
			text: "COPY (SELECT 1) TO STDOUT",
			want: statementCheck{
				text:    "COPY (SELECT 1) TO STDOUT",
				command: "COPY",
				reason:  reasonNotRead,
			},
		},
		"insufficient privilege text": {
			text: "<insufficient privilege>",
			want: statementCheck{
				text:   "<insufficient privilege>",
				reason: reasonNotRead,
			},
		},
		"empty": {
			text: "  -- nothing",
			want: statementCheck{
				text:   "  -- nothing",
				reason: reasonNotRead,
			},
		},

		// Unreadable text.
		"unterminated string": {
			text: "SELECT 'abc",
			want: statementCheck{
				text:   "SELECT 'abc",
				reason: reasonUnreadable,
			},
		},
		"unterminated escape string": {
			text: `SELECT E'abc\'`,
			want: statementCheck{
				text:   `SELECT E'abc\'`,
				reason: reasonUnreadable,
			},
		},
		"unterminated dollar quote": {
			text: "SELECT $q$abc$x$",
			want: statementCheck{
				text:   "SELECT $q$abc$x$",
				reason: reasonUnreadable,
			},
		},
		"unterminated nested comment": {
			text: "SELECT /* a /* b */ 1",
			want: statementCheck{
				text:   "SELECT /* a /* b */ 1",
				reason: reasonUnreadable,
			},
		},
		"quote right after a number": {
			text: "SELECT 1E'\\' ' ; DELETE FROM t; --'",
			want: statementCheck{
				text:   "SELECT 1E'\\' ' ; DELETE FROM t; --'",
				reason: reasonUnreadable,
			},
		},
		"unterminated quoted identifier": {
			text: `SELECT "abc FROM t`,
			want: statementCheck{
				text:   `SELECT "abc FROM t`,
				reason: reasonUnreadable,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, checkStatement(tc.text))
		})
	}
}
