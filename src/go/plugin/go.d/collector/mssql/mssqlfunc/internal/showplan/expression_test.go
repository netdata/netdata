// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadableExpression(t *testing.T) {
	tests := map[string]struct {
		query      string
		expression string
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
			want:       "t.status = 1 AND t.total > 5.00 AND t.delta = -7 AND t.name like N'It''s%' AND t.created < '2026-12-01 00:00:00.000'",
		},
		"values that the query text does not have": {
			query:      "(@id int, @name nvarchar(100))SELECT 1 FROM t WHERE id = @id AND name = @name AND status = 1 OPTION (RECOMPILE)",
			expression: "[t].[id]=(4242) AND [t].[name]=N'Customer '' 77' AND [t].[status]=(1) AND [t].[rate]<=(-1.5e+003) AND [t].[key]=0x1F2E",
			want:       "t.id = ? AND t.name = ? AND t.status = 1 AND t.rate <= ? AND t.key = ?",
			wantAll:    "t.id = 4242 AND t.name = N'Customer '' 77' AND t.status = 1 AND t.rate <= -1.5e+003 AND t.key = 0x1F2E",
		},
		"part of a value is not the value": {
			query:      "SELECT 1 FROM t WHERE a = 42 AND b = 'user'",
			expression: "[t].[a]=(424) AND [t].[b]='user5' AND [t].[c]='42'",
			want:       "t.a = ? AND t.b = ? AND t.c = ?",
			wantAll:    "t.a = 424 AND t.b = 'user5' AND t.c = '42'",
		},
		"sizes of data types and conversion styles are not values": {
			expression: "CONVERT_IMPLICIT(decimal(10,2),[t].[qty],0)*CONVERT(varchar(max),[t].[a],121)=(10)",
			want:       "CONVERT_IMPLICIT(decimal(10,2),t.qty,0)*CONVERT(varchar(max),t.a,121) = ?",
			wantAll:    "CONVERT_IMPLICIT(decimal(10,2),t.qty,0)*CONVERT(varchar(max),t.a,121) = 10",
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
			assert.Equal(t, tc.want, readableExpression(tc.expression, LiteralsOf(tc.query)))
			wantAll := tc.wantAll
			if wantAll == "" {
				wantAll = tc.want
			}
			assert.Equal(t, wantAll, readableExpression(tc.expression, AllLiterals()))
		})
	}
}

// Whatever a plan says, the reader must not see a text that is not in the query.
func FuzzReadableExpression(f *testing.F) {
	f.Add("[t].[a]=N'x' OR [t].[b]=(-1)", "SELECT 1")
	f.Add("[a]]b] as [c].[d]<>'it''s'", "WHERE a = 'it''s'")
	f.Add("CONVERT(varchar(10),N'secret',0)", "")
	f.Fuzz(func(t *testing.T, expression, query string) {
		literals := LiteralsOf(query)
		for rest := readableExpression(expression, literals); rest != ""; {
			var found token
			found, rest = nextToken(rest)
			if found.kind == tokenString {
				assert.True(
					t,
					literals.shows(found.text),
					"%q shows %q",
					strings.ToValidUTF8(expression, "?"),
					found.text,
				)
			}
		}
	})
}
