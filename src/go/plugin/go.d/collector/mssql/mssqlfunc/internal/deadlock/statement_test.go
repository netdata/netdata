// SPDX-License-Identifier: GPL-3.0-or-later

package deadlock

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewStatement(t *testing.T) {
	tests := map[string]struct {
		frames []frame
		batch  string
		want   Statement
	}{
		"a statement in the middle of a batch": {
			frames: []frame{
				{Procedure: "adhoc", Line: 1, Start: "22", End: "44", Text: "\nunknown    "},
				{Procedure: "unknown", Line: 1, Text: "\nunknown    "},
			},
			batch: "\nBEGIN TRAN;UPDATE t SET;COMMIT   ",
			want: Statement{
				Text: "UPDATE t SET",
			},
		},
		"SQL Server puts a line end of Windows before the texts": {
			frames: []frame{
				{Procedure: "adhoc", Line: 3, Start: "24", End: "46", Text: "\r\nunknown    "},
			},
			batch: "\r\nBEGIN TRAN\r\nUPDATE t SET\r\nCOMMIT   ",
			want: Statement{
				Text: "UPDATE t SET",
			},
		},
		"offsets count UTF-16 units": {
			frames: []frame{
				{Procedure: "adhoc", Line: 1, Start: "22", End: "36", Text: "unknown"},
			},
			batch: "SELECT 😀; SELECT 2;COMMIT",
			want: Statement{
				Text: "SELECT 2",
			},
		},
		"to the end of the batch": {
			frames: []frame{
				{Procedure: "adhoc", Line: 1, Start: "18", Text: "unknown"},
			},
			batch: "SELECT 1;SELECT 2",
			want: Statement{
				Text: "SELECT 2",
			},
		},
		"SQL Server cut the batch inside the statement": {
			frames: []frame{
				{Procedure: "adhoc", Line: 1, Start: "18", End: "4000", Text: "unknown"},
			},
			batch: "SELECT 1;SELECT 2",
			want: Statement{
				Text: "SELECT 2…",
			},
		},
		"SQL Server cut the batch before the statement": {
			frames: []frame{
				{Procedure: "adhoc", Line: 1, Start: "3000", End: "4000", Text: "unknown"},
			},
			batch: "SELECT 1;SELECT 2",
			want:  Statement{},
		},
		"offsets reach only SQL Server padding": {
			frames: []frame{{Procedure: "adhoc", Start: "18", End: "40", Text: "unknown"}},
			batch:  "\nSELECT 1;   ",
			want:   Statement{},
		},
		"system procedures belong to the call from the client": {
			frames: []frame{
				{Procedure: "mssqlsystemresource.sys.xp_userlock", Line: 1, Text: "\nxp_userloc    "},
				{Procedure: "mssqlsystemresource.sys.sp_getapplock", Line: 202, Text: "\nexec @result    "},
				{Procedure: "adhoc", Line: 1, Text: "unknown"},
			},
			batch: "EXEC sp_getapplock @Resource = 'a'",
			want: Statement{
				Text: "EXEC sp_getapplock @Resource = 'a'",
			},
		},
		"no stack": {
			batch: "\nDBCC CHECKDB   ",
			want:  Statement{},
		},
		"unidentified frame": {
			frames: []frame{{Procedure: "unknown", Text: "unknown"}},
			batch:  "SELECT 1; UPDATE dbo.orders SET v = 2",
			want:   Statement{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, newStatement(test.frames, test.batch))
		})
	}
}

func TestPatternSQLDisplay(t *testing.T) {
	tests := map[string]struct {
		text string
		want string
	}{
		"strings and numbers": {
			text: "UPDATE t1 SET a = N'it''s', b = 'x', c = -1.5e3 WHERE id = 0xFF;",
			want: "UPDATE t1 SET a = ?, b = ?, c = ? WHERE id = ?",
		},
		"signs in expressions and lists": {
			text: "UPDATE t SET v=price -1, w = - /* x */ 1 WHERE id IN (-2,+3)",
			want: "UPDATE t SET v=price -?, w = ? WHERE id IN (?)",
		},
		"lists of any length": {
			text: "SELECT 1 FROM t WHERE a IN (1, 2,3) AND b IN ('x')",
			want: "SELECT ? FROM t WHERE a IN (?) AND b IN (?)",
		},
		"parameters in lists": {
			text: "SELECT 1 WHERE id IN (@a,/* x */ 2,@b) AND v IN (1, /* y */ 2)",
			want: "SELECT ? WHERE id IN (@a, ?,@b) AND v IN (?)",
		},
		"comments and whitespace": {
			text: "SELECT a -- user 7\n\tFROM t /* request 'abc */ WHERE b = 1",
			want: "SELECT a FROM t WHERE b = ?",
		},
		"names keep their digits and quotes": {
			text: `SELECT @p1, [col 1], "col's 2" FROM #tmp1`,
			want: `SELECT @p1, [col 1], "col's 2" FROM #tmp1`,
		},
		"names with an escaped bracket or quote": {
			text: `SELECT [a]]'b], "c""'d" FROM t WHERE e = 'x'`,
			want: `SELECT [a]]'b], "c""'d" FROM t WHERE e = ?`,
		},
		"nested comments can contain quotes": {
			text: "UPDATE t SET v=/* outer /* nested */ don't */ 'alpha' WHERE id=1",
			want: "UPDATE t SET v= ? WHERE id=?",
		},
		"delimited names keep spaces and punctuation": {
			text: "UPDATE [a  b] SET [?,?]=n'hi' WHERE [/* */]=1",
			want: "UPDATE [a  b] SET [?,?]=? WHERE [/* */]=?",
		},
		"line comment with a carriage return": {
			text: "SELECT 1 -- name\rFROM t",
			want: "SELECT ? FROM t",
		},
		"a string that SQL Server cut": {
			text: "UPDATE t SET note = N'card 41",
			want: "UPDATE t SET note = ?",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			text, _ := patternSQL(test.text)
			assert.Equal(t, test.want, text)
		})
	}
}

func TestPattern(t *testing.T) {
	waits := func(text, object string) Session {
		return Session{
			Statement: Statement{
				Text: text,
			},
			Waited: []Lock{
				{Kind: "keylock", Object: object, Mode: "X"},
			},
		}
	}
	base := Deadlock{Sessions: []Session{
		waits("UPDATE a SET v = 1 WHERE id = 1", "a"),
		waits("UPDATE b SET v = 1 WHERE id = 2", "b"),
	}}.Pattern(true)

	same := map[string][]Session{
		"other values and another order": {
			waits("UPDATE b SET v = 5 WHERE id = 6", "b"),
			waits("UPDATE a SET v = 7 WHERE id = 8", "a"),
		},
		"parameters instead of values": {
			waits("UPDATE a SET v = @p1 WHERE id = @p2", "a"),
			waits("UPDATE b SET v = @value WHERE id = @id", "b"),
		},
		"a statement that several sessions ran": {
			waits("UPDATE a SET v = 1 WHERE id = 1", "a"),
			waits("UPDATE a SET v = 2 WHERE id = 1", "a"),
			waits("UPDATE b SET v = 1 WHERE id = 2", "b"),
		},
	}
	for name, sessions := range same {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, base.ID, Deadlock{Sessions: sessions}.Pattern(false).ID)
		})
	}

	other := map[string][]Session{
		"another object": {
			waits("UPDATE a SET v = 1 WHERE id = 1", "a"),
			waits("UPDATE b SET v = 1 WHERE id = 2", "c"),
		},
		"another statement": {
			waits("UPDATE a SET v = 1 WHERE id = 1", "a"),
			waits("DELETE b WHERE id = 2", "b"),
		},
	}
	for name, sessions := range other {
		t.Run(name, func(t *testing.T) {
			assert.NotEqual(t, base.ID, Deadlock{Sessions: sessions}.Pattern(false).ID)
		})
	}
}

func TestPattern_RequiresEveryStatement(t *testing.T) {
	known := Session{Statement: Statement{Text: "UPDATE t SET v=2 WHERE id=1"}}
	for name, sql := range map[string]string{
		"missing":      "",
		"comment only": "/* truncated",
		"empty tokens": " -- a comment\n ; ",
	} {
		t.Run(name, func(t *testing.T) {
			d := Deadlock{Sessions: []Session{known, {Statement: Statement{Text: sql}, Batch: "SELECT earlier"}}}
			assert.Empty(t, d.Pattern(true))
			assert.Empty(t, d.Pattern(false))
		})
	}
	// A procedure and line identify the statement even when SQL Server omitted its text.
	d := Deadlock{Sessions: []Session{known, {Statement: Statement{Procedure: "shop.dbo.charge", Line: 7}}}}
	full := d.Pattern(true)
	require.NotEmpty(t, full.ID)
	assert.Len(t, full.Sides, 2)
	assert.Equal(t, full.ID, d.Pattern(false).ID)
}

func TestPatternSQLTokens(t *testing.T) {
	pattern := func(sql string) Pattern {
		return Deadlock{Sessions: []Session{{
			Statement: Statement{Text: sql},
			Waited:    []Lock{{Kind: "keylock", Object: "dbo.t", Mode: "X"}},
		}}}.Pattern(true)
	}
	for name, tc := range map[string]struct {
		left, right string
		same        bool
	}{
		"first value after TOP": {"INSERT INTO t(v) SELECT TOP 1 -5 FROM src", "INSERT INTO t(v) SELECT TOP 1 5 FROM src", true},
		"TOP expression":        {"SELECT TOP (1) -5 FROM t", "SELECT TOP (1) 5 FROM t", true},
		"TOP modifiers": {
			"SELECT TOP ((1)) PERCENT WITH TIES -5, id FROM t ORDER BY id",
			"SELECT TOP ((1)) PERCENT WITH TIES 5, id FROM t ORDER BY id",
			true,
		},
		"binary after TOP":           {"SELECT TOP (1) x-5 FROM t", "SELECT TOP (1) x+5 FROM t", false},
		"output value":               {"UPDATE t SET v=1 OUTPUT -5, inserted.id", "UPDATE t SET v=1 OUTPUT 5, inserted.id", true},
		"column after TOP":           {"SELECT TOP (2) output -5 FROM t", "SELECT TOP (2) output +5 FROM t", false},
		"binary after literal":       {"SELECT TOP (1) -5 -1 FROM t", "SELECT TOP (1) 5 +1 FROM t", false},
		"output column":              {"SELECT output-5 FROM t", "SELECT output+5 FROM t", false},
		"qualified column":           {"SELECT t.output-5 FROM t", "SELECT t.output+5 FROM t", false},
		"negative value":             {"SET x=-5", "SET x=5", true},
		"positive sign":              {"SET x=+5", "SET x=@p", true},
		"signed list":                {"WHERE id IN (-1, +2, - /* x */ .03e+4)", "WHERE id IN (5)", true},
		"signed arithmetic operand":  {"SET x=a - -5", "SET x=a-1", true},
		"binary sign proximity":      {"SET x=a -1", "SET x=a - 1", true},
		"binary signs":               {"SET x=a -1", "SET x=a + 1", false},
		"subtraction after function": {"SET x=abs(a)-2", "SET x=abs(a)+2", false},
		"literal subtraction":        {"SET x=5-1", "SET x=5+1", false},
		"negative range":             {"WHERE x BETWEEN -5 AND +6", "WHERE x BETWEEN 3 AND 4", true},
		"case values":                {"SET x=CASE WHEN a < -2 THEN -3 ELSE +5 END", "SET x=CASE WHEN a < 2 THEN 3 ELSE 5 END", true},
		"embedded at sign":           {"SET cost@home=1", "SET cost@away=1", false},
		"delimited identifiers":      {"SET [cost@home]=1", "SET [cost@away]=1", false},
		"system functions":           {"SET x=@@ROWCOUNT", "SET x=@@SPID", false},
		"IN list length":             {"SET x=1 WHERE id IN (1,2)", "SET x=2 WHERE id IN (3)", true},
		"comments in IN list":        {"WHERE id IN (1, /* x */ 2)", "WHERE id IN (3,4)", true},
		"parameters in IN list":      {"WHERE id IN (@p1,@p2)", "WHERE id IN (3,4)", true},
		"expression in IN list":      {"WHERE id IN (@p1,2+1)", "WHERE id IN (3,4)", false},
		"parameter and value":        {"SET x=@value", "SET x=2", true},
		"nested comment":             {"SET x=/* outer /* nested */ don't */ 'alpha'", "SET x= 'beta'", true},
		"values in a function call":  {"SET x=round(1,2)", "SET x=round(1,2,3)", false},
	} {
		t.Run(name, func(t *testing.T) {
			a, b := pattern(tc.left), pattern(tc.right)
			assert.Equal(t, tc.same, a.ID == b.ID, "%s vs %s", a.Sides[0].Statement.Text, b.Sides[0].Statement.Text)
		})
	}
}
