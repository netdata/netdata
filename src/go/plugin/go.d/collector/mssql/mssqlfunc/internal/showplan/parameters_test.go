// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWithoutParameters(t *testing.T) {
	tests := map[string]struct {
		query string
		want  string // empty when the text stays as it is
	}{
		"one parameter":                 {"(@id int)SELECT 1 WHERE 1 = @id", "SELECT 1 WHERE 1 = @id"},
		"types with brackets":           {"(@a decimal(18,2),@b nvarchar(max),@c varchar(10))SELECT 1", "SELECT 1"},
		"last type without brackets":    {"(@a nvarchar(50),@b int)SELECT 1", "SELECT 1"},
		"parameters of SQL Server":      {"(@1 tinyint,@2 varchar(8000))SELECT * FROM [t]", "SELECT * FROM [t]"},
		"type with a schema":            {"(@a sys.geometry,@b dbo.[Order lines] READONLY)SELECT 1", "SELECT 1"},
		"quoted names with brackets":    {`(@a [dbo].[a ]](b],@b "x"")"."y(")SELECT 1`, "SELECT 1"},
		"type of several words":         {"(@a national character varying(20), @b double precision)SELECT 1", "SELECT 1"},
		"unusual names":                 {"(@ int,@@b int,@#c$ int,@номер int)SELECT 1", "SELECT 1"},
		"spaces and line breaks":        {"(  @a int\r\n,\t@b decimal( 18 , 2 )  )\r\n  SELECT 1\r\n", "SELECT 1\r\n"},
		"default values":                {"(@a int = -1 OUTPUT, @b nvarchar(9) = N'it''s ) x(')SELECT 1", "SELECT 1"},
		"comments":                      {"(/* ( */ @a -- )\n int /* ) */, @b AS int)SELECT 1", "SELECT 1"},
		"statement starts with bracket": {"(@id int)(SELECT @id) UNION (SELECT 2)", "(SELECT @id) UNION (SELECT 2)"},
		"statement starts with comment": {"(@id int)/* orders */ SELECT @id", "/* orders */ SELECT @id"},

		"no list":                      {"SELECT id FROM t WHERE id IN (@a, @b)", ""},
		"union in brackets":            {"(SELECT 1) UNION (SELECT 2)", ""},
		"subquery with a variable":     {"(SELECT @a int) UNION (SELECT 2)", ""},
		"values in brackets":           {"(@a, @b)", ""},
		"calculation in brackets":      {"(@a + 1) * 2", ""},
		"procedure":                    {"CREATE PROCEDURE p (@id int) AS SELECT @id", ""},
		"cut in the first name":        {"(@custom...", ""},
		"cut in the list":              {"(@a int,@b nvarchar(5...", ""},
		"cut in a comment of the list": {"(@a int, /* )SELECT", ""},
		"cut in a quoted name":         {"(@a [dbo)SELECT", ""},
		"cut after the list":           {"(@a int)", ""},
		"only a bracket":               {"(", ""},
		"empty":                        {"", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			want := tc.want
			if want == "" {
				want = tc.query
			}
			assert.Equal(t, want, WithoutParameters(tc.query))
		})
	}
}
