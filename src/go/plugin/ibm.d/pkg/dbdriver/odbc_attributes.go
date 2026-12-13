// SPDX-License-Identifier: GPL-3.0-or-later

package dbdriver

import "strings"

// ODBCAttributes are the attributes of an ODBC connection string by upper-case
// keyword, each with every value it was given.
type ODBCAttributes map[string][]string

// Single returns the value of a keyword given at most once, "" when it is
// absent, and false when it repeats: drivers disagree on which value wins.
func (a ODBCAttributes) Single(keyword string) (string, bool) {
	switch values := a[keyword]; len(values) {
	case 0:
		return "", true
	case 1:
		return values[0], true
	default:
		return "", false
	}
}

// ParseODBCAttributes parses an ODBC connection string: "keyword=value" pairs
// separated by ';', keywords ignoring case and surrounding spaces trimmed, and
// a value in braces kept as written, holding ';' and "}}" for '}'. It reports
// false for an unterminated brace.
func ParseODBCAttributes(dsn string) (ODBCAttributes, bool) {
	attrs := ODBCAttributes{}
	for rest := dsn; rest != ""; {
		var pair string
		pair, rest, _ = strings.Cut(rest, ";")
		keyword, value, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		if braced, ok := strings.CutPrefix(strings.TrimLeft(value, " \t"), "{"); ok {
			var closed bool
			if value, rest, closed = cutBraced(braced + ";" + rest); !closed {
				return nil, false
			}
		} else {
			value = strings.TrimSpace(value)
		}
		keyword = strings.ToUpper(strings.TrimSpace(keyword))
		attrs[keyword] = append(attrs[keyword], value)
	}
	return attrs, true
}

// cutBraced returns the value of a braced text up to its closing brace and
// the text after the ';' that follows it.
func cutBraced(text string) (value, rest string, closed bool) {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] != '}' {
			b.WriteByte(text[i])
			continue
		}
		if i+1 < len(text) && text[i+1] == '}' {
			b.WriteByte('}')
			i++
			continue
		}
		_, rest, _ = strings.Cut(text[i+1:], ";")
		return b.String(), rest, true
	}
	return "", "", false
}
