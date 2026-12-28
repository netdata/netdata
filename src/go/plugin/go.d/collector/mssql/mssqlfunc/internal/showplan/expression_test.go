// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadableExpression(t *testing.T) {
	tests := map[string]struct {
		query      string
		expression string
		constants  []string
		want       string
		wantAll    string // with every value shown; empty when it is the same
	}{
		"names lose their brackets and the parts that repeat": {
			expression: "[shop].[dbo].[orders].[id] as [o].[id]=[shop].[dbo].[order_items].[order_id]",
			want:       "o.id = order_items.order_id",
		},
		"names that need brackets keep them": {
			expression: "[shop].[dbo].[my table].[a]]b] as [t].[a]]b]=[Expr1003]",
			want:       "t.[a]]b] = Expr1003",
		},
		"functions keep their schema": {
			expression: "[shop].[dbo].[net_price]([t].[price])>=[@limit]",
			want:       "dbo.net_price(t.price) >= @limit",
		},
		"values of the query text": {
			query:      "SELECT 1 FROM t WHERE status = 1 AND total > 5 AND delta = -7 AND name LIKE 'It''s%' AND created < '2026-12-01'",
			expression: "[t].[status]=(1) AND [t].[total]>(5.00) AND [t].[delta]=(-7) AND [t].[name] like N'It''s%' AND [t].[created]<'2026-12-01 00:00:00.000'",
			want:       "t.status = 1 AND t.total > 5.00 AND t.delta = -7 AND t.name like N'It''s%' AND t.created < ?",
			wantAll:    "t.status = 1 AND t.total > 5.00 AND t.delta = -7 AND t.name like N'It''s%' AND t.created < '2026-12-01 00:00:00.000'",
		},
		"values that the query text does not have": {
			query:      "(@id int, @name nvarchar(100))SELECT 1 FROM t WHERE id = @id AND name = @name AND status = 1 OPTION (RECOMPILE)",
			expression: "[t].[id]=(4242) AND [t].[name]=N'Customer '' 77' AND [t].[status]=(1) AND [t].[rate]<=(-1.5e+003) AND [t].[key]=0x1F2E",
			want:       "t.id = ? AND t.name = ? AND t.status = 1 AND t.rate <= ? AND t.key = ?",
			wantAll:    "t.id = 4242 AND t.name = N'Customer '' 77' AND t.status = 1 AND t.rate <= -1.5e+003 AND t.key = 0x1F2E",
		},
		"numbers are compared by their value": {
			query:      "SELECT 1 FROM t WHERE a = 1.2e+01 AND b = 4.24242E42 AND c < .5 AND d = -$7.5",
			expression: "[t].[a]=(1.2e+010) OR [t].[a]=(1.2e+001) OR [t].[a]=(12) OR [t].[b]=(4.2424200000000002e+042) OR [t].[c]<(0.5) OR [t].[c]=(5) OR [t].[d]=($-7.5000)",
			want:       "t.a = ? OR t.a = 1.2e+001 OR t.a = 12 OR t.b = ? OR t.c < 0.5 OR t.c = ? OR t.d = $-7.5000",
			wantAll:    "t.a = 1.2e+010 OR t.a = 1.2e+001 OR t.a = 12 OR t.b = 4.2424200000000002e+042 OR t.c < 0.5 OR t.c = 5 OR t.d = $-7.5000",
		},
		"a value without quotes is shown only when all of it is in the query text": {
			query:      "SELECT 1 FROM t WHERE a <> '' AND b = 'x' AND c = 42 AND d = 'Jane ''x'''",
			expression: "[t].[e]=Jane'' OR [t].[e]=Jane ''x'' OR [t].[e]=4$2 OR [t].[e]=42",
			constants:  []string{"Jane''", "Jane ''x''", "4$2", "42"},
			want:       "t.e = ? OR t.e = Jane ''x'' OR t.e = ? OR t.e = 42",
			wantAll:    "t.e = Jane'' OR t.e = Jane ''x'' OR t.e = 4$2 OR t.e = 42",
		},
		"part of a value is not the value": {
			query:      "SELECT 1 FROM t WHERE a = 42 AND b = 'user'",
			expression: "[t].[a]=(424) AND [t].[b]='user5' AND [t].[c]='42'",
			want:       "t.a = ? AND t.b = ? AND t.c = ?",
			wantAll:    "t.a = 424 AND t.b = 'user5' AND t.c = '42'",
		},
		"the size of a data type and the default style of a conversion are not values": {
			query:      "SELECT 1 FROM t WHERE CONVERT(varchar(max), a, 121) = @a",
			expression: "CONVERT_IMPLICIT(decimal(10,2),[t].[qty],0)*CONVERT(varchar(max),[t].[a],121)=TRY_CAST([t].[b] AS char(65))",
			want:       "CONVERT_IMPLICIT(decimal(10,2),t.qty,0)*CONVERT(varchar(max),t.a,121) = TRY_CAST(t.b AS char(65))",
		},
		"a parameter can be the style of a conversion or the argument of a function": {
			expression: "CONVERT(varchar(30),[t].[a],112)=char((65)) OR CONVERT(int,4242,0)=[t].[b]",
			want:       "CONVERT(varchar(30),t.a,?) = char(?) OR CONVERT(int,?,0) = t.b",
			wantAll:    "CONVERT(varchar(30),t.a,112) = char(65) OR CONVERT(int,4242,0) = t.b",
		},
		"words of SQL Server": {
			expression: "CONVERT(bit,CASE WHEN [a] IS NOT NULL THEN [b] ELSE NULL END,0) AND dateadd(day,[c],getdate())>[d] AT TIME ZONE [e]" +
				" OR [t].[f] like [@p] escape [g] OR OPENJSON_DEFAULT.[key]=[h].GetLevel() OR @@rowcount>[i]" +
				" OR CONVERT_IMPLICIT(int,XML Reader with XPath filter.[value],0)=[j]",
			want: "CONVERT(bit,CASE WHEN a IS NOT NULL THEN b ELSE NULL END,0) AND dateadd(day,c,getdate()) > d AT TIME ZONE e" +
				" OR t.f like @p escape g OR OPENJSON_DEFAULT.key = h.GetLevel() OR @@rowcount > i" +
				" OR CONVERT_IMPLICIT(int,XML Reader with XPath filter.value,0) = j",
		},
		"money": {
			query:      "SELECT 1 FROM t WHERE a > $7.5 AND b = -8.25",
			expression: "[t].[a]>($7.5000) AND [t].[b]=($-8.2500) AND [t].[c]=($4242.5000) AND [t].[d]=($-4242.5000) AND [t].[e]=($-7.5000)",
			want:       "t.a > $7.5000 AND t.b = $-8.2500 AND t.c = ? AND t.d = ? AND t.e = ?",
			wantAll:    "t.a > $7.5000 AND t.b = $-8.2500 AND t.c = $4242.5000 AND t.d = $-4242.5000 AND t.e = $-7.5000",
		},
		"the sign of a number": {
			query:      "SELECT 1 FROM t WHERE a > 7",
			expression: "[t].[a]>(7) AND [t].[b]=(-7)",
			want:       "t.a > 7 AND t.b = ?",
			wantAll:    "t.a > 7 AND t.b = -7",
		},
		"negative literals do not authorize their magnitude": {
			query:      "SELECT -7, - $8 FROM t WHERE a = - /* scale */ 9",
			expression: "[a]=(-7) OR [a]=(7) OR [a]=($-8.00) OR [a]=($8.00) OR [a]=(-9) OR [a]=(9)",
			want:       "a = -7 OR a = ? OR a = $-8.00 OR a = ? OR a = -9 OR a = ?",
			wantAll:    "a = -7 OR a = 7 OR a = $-8.00 OR a = $8.00 OR a = -9 OR a = 9",
		},
		"subtraction does not authorize a negative value": {
			query:      "SELECT a - 7, [b]-8, abs(c) - 9 FROM t",
			expression: "[a]=(-7) OR [b]=(-8) OR [c]=(-9)",
			want:       "a = ? OR b = ? OR c = ?",
			wantAll:    "a = -7 OR b = -8 OR c = -9",
		},
		"contents of comments and identifiers are not literals": {
			query:      "SELECT [3], \"4\" /* 5 /* nested */ 6 */ FROM t -- 7\nWHERE a = 8",
			expression: "[a] IN ((3),(4),(5),(6),(7),(8))",
			want:       "a IN (?,?,?,?,?,8)",
			wantAll:    "a IN (3,4,5,6,7,8)",
		},
		"midnight is part of the text even for a date-like string": {
			query:      "SELECT 'pending', '2026-12-01', 'sent 00:00:00'",
			expression: "[a]=N'pending 00:00:00' OR [b]='2026-12-01 00:00:00' OR [c]='sent' OR [d]='sent 00:00:00'",
			want:       "a = ? OR b = ? OR c = ? OR d = 'sent 00:00:00'",
			wantAll:    "a = N'pending 00:00:00' OR b = '2026-12-01 00:00:00' OR c = 'sent' OR d = 'sent 00:00:00'",
		},
		"truncated text does not authorize a complete value": {
			query:      "SELECT N'unfinished",
			expression: "[a]=N'unfinished'",
			want:       "a = ?",
			wantAll:    "a = N'unfinished'",
		},
		"an unparenthesized negative plan value is one literal": {
			query:      "SELECT 7",
			expression: "[a]=-7 OR [b]=7",
			want:       "a = ? OR b = 7",
			wantAll:    "a = -7 OR b = 7",
		},
		"parentheses do not drop a unary sign": {
			query:      "SELECT -(7), - ( /* x */ (8) ), a-(9) FROM t",
			expression: "[a]=(-7) OR [b]=(7) OR [c]=(-8) OR [d]=(8) OR [e]=(-9)",
			want:       "a = -7 OR b = ? OR c = -8 OR d = ? OR e = ?",
			wantAll:    "a = -7 OR b = 7 OR c = -8 OR d = 8 OR e = -9",
		},
		"numeric lookalikes cannot match by rounding or underflow": {
			query:      "SELECT 12, 0, 1, 9007199254740992",
			expression: "[a]=1_2e0 OR [b]=1e-400000 OR [c]=(1.00000000000000001e0) OR [d]=(9007199254740993e0)",
			constants:  []string{"1_2e0", "1e-400000", "(1.00000000000000001e0)", "(9007199254740993e0)"},
			want:       "a = ? OR b = ? OR c = ? OR d = ?",
			wantAll:    "a = 1_2e0 OR b = 1e-400000 OR c = 1.00000000000000001e0 OR d = 9007199254740993e0",
		},
		"unique identifiers": {
			query:      "SELECT 1 FROM t WHERE a = '6F9619FF-8B86-D011-B42D-00C04FC964FF'",
			expression: "[t].[a]={guid'6F9619FF-8B86-D011-B42D-00C04FC964FF'} OR [t].[a]={guid'00000000-8B86-D011-B42D-00C04FC964FF'}",
			want:       "t.a = {guid'6F9619FF-8B86-D011-B42D-00C04FC964FF'} OR t.a = ?",
			wantAll:    "t.a = {guid'6F9619FF-8B86-D011-B42D-00C04FC964FF'} OR t.a = {guid'00000000-8B86-D011-B42D-00C04FC964FF'}",
		},
		"a parameter without a value": {
			expression: "[t].[a]=(1) OR NULL",
			want:       "t.a = ? OR ?",
			wantAll:    "t.a = 1 OR NULL",
		},
		"NULL in the query text": {
			query:      "SELECT COALESCE(a, NULL) FROM t",
			expression: "isnull([t].[a],NULL)",
			want:       "isnull(t.a,NULL)",
		},
		"values without quotes": {
			query:      "SELECT 1 FROM t WHERE a = 'x' AND b = @b",
			expression: "[t].[a]=x AND [t].[b]=Jane [Roe] ''q'' and (1) AND [t].[c]=/42/43/ AND [t].[d].STEquals(POINT (24.24 42.42)) AND [t].[b]>Jane",
			constants:  []string{"x", "Jane [Roe] ''q'' and (1)", "/42/43/", "POINT (24.24 42.42)", "Jane"},
			want:       "t.a = x AND t.b = ? AND t.c = ? AND t.d.STEquals(?) AND t.b > ?",
			wantAll:    "t.a = x AND t.b = Jane [Roe] ''q'' and (1) AND t.c = /42/43/ AND t.d.STEquals(POINT (24.24 42.42)) AND t.b > Jane",
		},
		"a value without quotes that is not where it must be": {
			expression: "[t].[a]<=Jane [Roe]",
			constants:  []string{"=Jane [Roe]"},
			want:       "?",
			wantAll:    "t.a <= Jane Roe",
		},
		"a word that SQL Server does not use": {
			expression: "[t].[a]=(1) AND [t].[b]=Jane [Roe]",
			want:       "?",
			wantAll:    "t.a = 1 AND t.b = Jane Roe",
		},
		"existing spaces around an operator": {
			expression: "[Chk1002]  =  [CWT].[CHECKSUM1]",
			want:       "Chk1002 = CWT.CHECKSUM1",
		},
		"unfinished quotes": {
			expression: "[t].[a]=N'secret",
			want:       "t.a = ?",
			wantAll:    "t.a = N'secret",
		},
		"nothing": {},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, readableExpression(tc.expression, tc.constants, LiteralsOf(tc.query)))
			wantAll := tc.wantAll
			if wantAll == "" {
				wantAll = tc.want
			}
			assert.Equal(t, wantAll, readableExpression(tc.expression, tc.constants, AllLiterals()))
		})
	}
}

func TestReadableExpressionOverlappingPrefixes(t *testing.T) {
	// A repeated prefix could otherwise require checking nearly the whole suffix at each operator.
	prefix := strings.Repeat("[x]+", 1000)
	value := prefix + "[secret]"
	expression := prefix + value
	assert.Equal(t, hiddenValue, readableExpression(expression, []string{value}, Literals{}))
	assert.Contains(t, readableExpression(expression, []string{value}, AllLiterals()), "[secret]")
}

func TestReadableExpressionManyValues(t *testing.T) {
	const n = 2000
	parts, constants := make([]string, n), make([]string, n)
	for i := range parts {
		constants[i] = fmt.Sprintf("Customer %04d", i)
		parts[i] = "[shop].[dbo].[customers].[region] as [c].[region]=" + constants[i]
	}
	got := readableExpression(strings.Join(parts, " OR "), constants, Literals{})
	assert.Equal(t, strings.Repeat("c.region = ? OR ", n-1)+"c.region = ?", got)
}

// Aliases and unquoted constants can both occur thousands of times in one predicate.
func BenchmarkReadableExpression(b *testing.B) {
	for _, n := range []int{500, 1000, 2000, 4000} {
		for _, kind := range []string{"aliases", "unquoted"} {
			b.Run(fmt.Sprintf("%s/%d", kind, n), func(b *testing.B) {
				parts, constants := make([]string, n), make([]string, n)
				for i := range parts {
					if kind == "aliases" {
						parts[i], constants[i] = "[shop].[dbo].[customers].[region] as [c].[region]=(3)", "(3)"
					} else {
						constants[i] = fmt.Sprintf("Customer %04d", i)
						parts[i] = "[c].[region]=" + constants[i]
					}
				}
				expression := strings.Join(parts, " OR ")
				b.ReportAllocs()
				for b.Loop() {
					if readableExpression(expression, constants, Literals{}) == hiddenValue {
						b.Fatal("the predicate was lost")
					}
				}
			})
		}
	}
}

// A number, a text or a word with a digit in the result is in the query text, or it is a name, a size or a style.
func FuzzReadableExpression(f *testing.F) {
	f.Add("[t].[a]=N'x' OR [t].[b]=(-1)", "SELECT 1")
	f.Add("[a]]b] as [c].[d]<>'it''s'", "WHERE a = 'it''s'")
	f.Add("CONVERT(varchar(10),N'secret',0)", "")
	f.Add("[t].[a]=($4242.5000) AND [t].[b]=($-4242.5000)", "")
	f.Add("CONVERT(int,4242)+char(65)+CONVERT(varchar(30),[a],112)", "")
	f.Add("CONVERT(int,[a], 0)", "")
	f.Add("[].(7)", "7")
	f.Add("(-7).A", "-7")
	f.Add("[a]=(-7) OR [b]=(7)", "SELECT -7")
	f.Add("[a]={guid'6F9619FF-8B86-D011-B42D-00C04FC964FF'} AND [b]=6F9619FF-8B86", "WHERE a = 6")
	sizes := regexp.MustCompile(`(?i)\b(?:` + strings.Join(dataTypes, "|") + `)\((?:max|\d+(?:,\d+)?)\)`)
	f.Fuzz(func(t *testing.T, expression, query string) {
		literals := LiteralsOf(query)
		shown := readableExpression(expression, nil, literals)
		previous := token{}
		for rest := sizes.ReplaceAllString(shown, "type"); rest != ""; {
			var found token
			found, rest = nextToken(rest)
			if found.kind == tokenSpace {
				continue
			}
			ok := true
			switch found.kind {
			case tokenString:
				ok = literals.shows(found.text)
			case tokenNumber:
				ok = literals.shows(found.text) || previous.text == "-" && literals.shows("-"+found.text) || found.text == "0" && previous.text == ","
			case tokenWord:
				ok = !strings.ContainsFunc(found.text, unicode.IsDigit) ||
					strings.Contains(expression, "["+found.text) || // a name
					strings.HasPrefix(rest, "(") || strings.HasPrefix(rest, ".") || previous.text == "." ||
					strings.HasPrefix(found.text, "@")
			}
			require.True(t, ok, "%q shows %q in %q", expression, found.text, shown)
			previous = found
		}
	})
}

// SQL Server can write any text into an expression without quotes. The result does not depend on that text.
func FuzzReadableExpression_ValueWithoutQuotes(f *testing.F) {
	for _, value := range []string{
		"Jane Roe [secret] ''q'' and (1)", "=x [secret]", " [secret]", "[secret]", "/42/43/", "POINT (24.24 42.42)", "-42",
		"4.2e+010", "慊敮", "fn(x)", "@x", "ColumnA", "NULL", "''", "N''x [y]", "{guid''", "42é", "$", "($4) [x]",
	} {
		f.Add(value)
	}
	literals := LiteralsOf("SELECT 1")
	parts := regexp.MustCompile(`^(?:TableT|ColumnA|ColumnB|OR|[.=?1() ])*$`)
	f.Fuzz(func(t *testing.T, value string) {
		if value == "" || literals.showsUnquoted(strings.Trim(value, "()")) {
			return
		}
		shown := readableExpression(
			"[TableT].[ColumnA]="+value+" OR [TableT].[ColumnB]=(1)",
			[]string{value, "(1)"},
			literals,
		)
		require.Regexp(t, parts, shown, "%q", value)
	})
}
