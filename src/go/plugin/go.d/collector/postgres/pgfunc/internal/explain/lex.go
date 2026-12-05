// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import "strings"

// This file holds how EXPLAIN output is lexed: byte classes, quoting, identifiers and numbers. The byte classes follow
// the digit, ident_start and ident_cont classes of PostgreSQL's scan.l. The statement checker keeps its own copies:
// it scans input SQL strictly, while this package reads EXPLAIN output leniently.

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// Bytes of multibyte characters count as identifier letters, as in the PostgreSQL lexer.
func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }

// quoteIdent quotes a name that is not a plain lower-case identifier, like quote_identifier() without the keyword
// check.
func quoteIdent(name string) string {
	plain := name != "" && !isDigit(name[0])
	for i := 0; plain && i < len(name); i++ {
		c := name[i]
		plain = c >= 'a' && c <= 'z' || isDigit(c) || c == '_'
	}
	if plain {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// planQuoteEnd finds the end of a PostgreSQL EXPLAIN literal or identifier, or the end of cut text.
func planQuoteEnd(text string, start int) int {
	quote := text[start]
	escape := quote == '\'' && start > 0 && (text[start-1] == 'E' || text[start-1] == 'e') &&
		(start == 1 || !isIdentCont(text[start-2]))
	for i := start + 1; i < len(text); i++ {
		switch {
		case escape && text[i] == '\\':
			i++
		case text[i] == quote:
			if i+1 == len(text) || text[i+1] != quote {
				return i + 1
			}
			i++
		}
	}
	return len(text)
}

// skipPlanIdent advances over one quoted or unquoted identifier component.
func skipPlanIdent(s string, i int) int {
	if i < len(s) && s[i] == '"' {
		return planQuoteEnd(s, i)
	}
	for i < len(s) && isIdentCont(s[i]) {
		i++
	}
	return i
}

// qualifierAt reports whether s[i] is the dot between a qualifier and the name it qualifies.
func qualifierAt(s string, i int) bool {
	return i+1 < len(s) && s[i] == '.' && (isIdentStart(s[i+1]) || s[i+1] == '"')
}

func skipNumber(s string, i int) int {
	for i < len(s) && isDigit(s[i]) {
		i++
	}
	if i+1 < len(s) && s[i] == '.' && isDigit(s[i+1]) {
		i++
		for i < len(s) && isDigit(s[i]) {
			i++
		}
	}
	if i+1 < len(s) && (s[i] == 'e' || s[i] == 'E') {
		j := i + 1
		if j+1 < len(s) && (s[j] == '+' || s[j] == '-') {
			j++
		}
		if j < len(s) && isDigit(s[j]) {
			i = j
			for i < len(s) && isDigit(s[i]) {
				i++
			}
		}
	}
	return i
}

func cutPlanIdentifierPart(s string) (part, rest string) {
	if strings.HasPrefix(s, `"`) {
		end := planQuoteEnd(s, 0)
		body := s[1:end]
		// If the name ends with the text, only an odd run of trailing quotes contains a closing delimiter.
		trailingQuotes := len(body) - len(strings.TrimRight(body, `"`))
		if end < len(s) || trailingQuotes%2 == 1 {
			body = body[:len(body)-1]
		}
		return strings.ReplaceAll(body, `""`, `"`), s[end:]
	}
	end := strings.IndexAny(s, ". ")
	if end < 0 {
		end = len(s)
	}
	return s[:end], s[end:]
}

// indexUnquoted returns the index of the first sep in s outside double-quoted identifiers, or -1. A quoted
// identifier can hold any text, including " on " or " (actual ". A doubled quote inside one toggles the state twice.
func indexUnquoted(s, sep string) int {
	quoted := false
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			quoted = !quoted
			continue
		}
		if !quoted && strings.HasPrefix(s[i:], sep) {
			return i
		}
	}
	return -1
}

// cutUnquoted is strings.Cut that skips separators inside double-quoted identifiers.
func cutUnquoted(s, sep string) (before, after string, found bool) {
	if i := indexUnquoted(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}
