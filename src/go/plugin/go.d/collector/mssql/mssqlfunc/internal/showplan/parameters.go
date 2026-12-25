// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"strings"
	"unicode"
)

// WithoutParameters returns a query text without the list of parameters that SQL Server puts before the statement:
// (@id int,@name nvarchar(50))SELECT ... No statement starts with a bracket, a variable and a type. Any other text stays
// as it is, also one that was cut inside the list. Query Store writes a plain list of its own. The text of a batch has
// the list as the client wrote it, with comments, default values and quoted names.
func WithoutParameters(query string) string {
	if !strings.HasPrefix(query, "(") {
		return query
	}
	name, rest := nextQueryToken(query[1:])
	dataType, rest := nextQueryToken(rest)
	if !strings.HasPrefix(name.text, "@") || dataType.kind != tokenWord && dataType.kind != tokenName {
		return query
	}
	for open := 1; open > 0; {
		if rest == "" {
			return query
		}
		var t token
		t, rest = nextQueryToken(rest)
		switch t.text {
		case "(":
			open++
		case ")":
			open--
		}
	}
	if statement := strings.TrimLeftFunc(rest, unicode.IsSpace); statement != "" {
		return statement
	}
	return query
}
