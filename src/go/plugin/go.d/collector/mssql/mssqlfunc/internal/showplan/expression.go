// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Literals says which values an expression of a plan may show. A plan holds values that its query text does not have:
// the values an application sent as parameters. Hidden values read "?".
type Literals struct {
	all   bool
	known map[string]struct{}
}

// AllLiterals shows every value.
func AllLiterals() Literals {
	return Literals{
		all: true,
	}
}

// LiteralsOf shows only the values that the query text, as the reader sees it, has as well.
func LiteralsOf(query string) Literals {
	known := make(map[string]struct{})
	for rest := query; rest != ""; {
		var t token
		if t, rest = nextToken(rest); t.kind == tokenString || t.kind == tokenNumber {
			known[literalKey(t.text)] = struct{}{}
		}
	}
	return Literals{
		known: known,
	}
}

func (l Literals) shows(literal string) bool {
	if l.all {
		return true
	}
	_, ok := l.known[literalKey(literal)]
	return ok
}

// literalKey makes a literal of the query text equal to the one SQL Server writes into the plan. The plan can add the N
// prefix, midnight to a date and zeros to a decimal number.
func literalKey(literal string) string {
	text, quoted := strings.CutSuffix(strings.TrimLeft(literal, "Nn"), "'")
	if !quoted {
		if whole, fraction, ok := strings.Cut(text, "."); ok {
			text = strings.TrimSuffix(whole+"."+strings.TrimRight(fraction, "0"), ".")
		}
		return text
	}
	if date, clock, ok := strings.Cut(text, " 00:00:00"); ok && strings.Trim(clock, ".0") == "" {
		return date
	}
	return text
}

type tokenKind uint8

const (
	tokenOther tokenKind = iota
	tokenSpace
	tokenName   // [bracketed]
	tokenWord   // keyword, function or type
	tokenNumber // 10, 10.5, 1e3 or 0x1F
	tokenString // 'text' or N'text'
	tokenCompare
)

type token struct {
	kind tokenKind
	text string
}

// nextToken splits the first token off a non-empty T-SQL expression.
func nextToken(s string) (token, string) {
	split := func(kind tokenKind, end int) (token, string) {
		return token{
			kind: kind,
			text: s[:end],
		}, s[end:]
	}
	first, size := utf8.DecodeRuneInString(s)
	switch {
	case first == '[':
		return split(tokenName, quotedEnd(s, 0, ']'))
	case first == '\'':
		return split(tokenString, quotedEnd(s, 0, '\''))
	case (first == 'N' || first == 'n') && strings.HasPrefix(s[1:], "'"):
		return split(tokenString, quotedEnd(s, 1, '\''))
	case unicode.IsDigit(first):
		return split(tokenNumber, numberEnd(s))
	case isWordRune(first):
		if end := strings.IndexFunc(s, func(r rune) bool { return !isWordRune(r) }); end > 0 {
			return split(tokenWord, end)
		}
		return split(tokenWord, len(s))
	case unicode.IsSpace(first):
		if end := strings.IndexFunc(s, func(r rune) bool { return !unicode.IsSpace(r) }); end > 0 {
			return split(tokenSpace, end)
		}
		return split(tokenSpace, len(s))
	case strings.ContainsRune("=<>!", first):
		if end := strings.IndexFunc(s, func(r rune) bool { return !strings.ContainsRune("=<>!", r) }); end > 0 {
			return split(tokenCompare, end)
		}
		return split(tokenCompare, len(s))
	}
	return split(tokenOther, size)
}

// quotedEnd returns the end of a quoted text whose opening quote is at open. A doubled closing quote belongs to it.
func quotedEnd(s string, open int, quote byte) int {
	for i := open + 1; i < len(s); i++ {
		if s[i] != quote {
			continue
		}
		if i+1 == len(s) || s[i+1] != quote {
			return i + 1
		}
		i++
	}
	return len(s)
}

func numberEnd(s string) int {
	hex := strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")
	for i := 1; i < len(s); i++ {
		c := s[i]
		exponentSign := !hex && (c == '+' || c == '-') && (s[i-1] == 'e' || s[i-1] == 'E')
		if c != '.' && !exponentSign && !isWordRune(rune(c)) {
			return i
		}
	}
	return len(s)
}

func isWordRune(r rune) bool {
	return r == '_' || r == '@' || r == '#' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// sizedTypes are the data types whose numbers in parentheses are a size, not a value.
var sizedTypes = []string{
	"binary", "char", "datetime2", "datetimeoffset", "decimal", "float", "nchar", "numeric", "nvarchar", "time",
	"varbinary", "varchar",
}

// readableExpression shortens an expression of a plan. SQL Server writes every name in full and in brackets, such as
// [shop].[dbo].[orders].[status] as [o].[status]=(1), which becomes o.status = 1.
func readableExpression(expression string, literals Literals) string {
	var out strings.Builder
	writeLiteral := func(shown bool, text string) {
		if !shown {
			text = "?"
		}
		out.WriteString(text)
	}
	var calls []string // the function or type of each open parenthesis
	word := ""         // the function or type right before the next token
	for rest := expression; rest != ""; {
		var t token
		t, rest = nextToken(rest)
		switch t.kind {
		case tokenName:
			var parts []string
			parts, rest = nameParts(t.text, rest)
			if after, ok := strings.CutPrefix(rest, " as ["); ok {
				t, rest = nextToken("[" + after)
				parts, rest = nameParts(t.text, rest)
			}
			out.WriteString(joinName(parts))
			word = ""
			continue
		case tokenString:
			writeLiteral(literals.shows(t.text), t.text)
		case tokenNumber:
			call := ""
			if len(calls) > 0 {
				call = calls[len(calls)-1]
			}
			size := slices.Contains(sizedTypes, call)
			style := strings.HasPrefix(call, "convert") && strings.HasPrefix(rest, ")") &&
				strings.HasSuffix(out.String(), ",")
			writeLiteral(size || style || literals.shows(t.text), t.text)
		case tokenSpace:
			if after, _ := nextToken(rest + " "); after.kind != tokenCompare { // which brings its own space
				out.WriteString(t.text)
			}
		case tokenCompare:
			out.WriteString(" " + t.text + " ")
			rest = strings.TrimLeft(rest, " ")
		case tokenWord:
			out.WriteString(t.text)
			word = strings.ToLower(t.text)
			continue
		default:
			switch t.text {
			case "(":
				// SQL Server puts constants into parentheses: (1), (-1).
				if constant, number, after, ok := parenthesizedNumber(rest); ok && word == "" {
					writeLiteral(literals.shows(number), constant)
					rest = after
					continue
				}
				calls = append(calls, word)
			case ")":
				if len(calls) > 0 {
					calls = calls[:len(calls)-1]
				}
			}
			out.WriteString(t.text)
		}
		word = ""
	}
	return out.String()
}

// parenthesizedNumber splits rest, which follows an opening parenthesis, into a number and what follows the closing
// parenthesis. The constant is the number with its sign.
func parenthesizedNumber(rest string) (constant, number, after string, ok bool) {
	unsigned := strings.TrimPrefix(rest, "-")
	if unsigned == "" {
		return "", "", "", false
	}
	t, after := nextToken(unsigned)
	if t.kind != tokenNumber || !strings.HasPrefix(after, ")") {
		return "", "", "", false
	}
	return rest[:len(rest)-len(after)], t.text, after[1:], true
}

// nameParts returns the parts of a name that starts with the bracketed first part.
func nameParts(first, rest string) ([]string, string) {
	parts := []string{first}
	for strings.HasPrefix(rest, ".[") {
		var t token
		t, rest = nextToken(rest[1:])
		parts = append(parts, t.text)
	}
	return parts, rest
}

// joinName keeps the last two parts of a name: the alias or table and the column, or the schema and the function.
func joinName(parts []string) string {
	parts = slices.Clone(parts[max(0, len(parts)-2):])
	for i := range parts {
		parts[i] = plainName(parts[i])
	}
	return strings.Join(parts, ".")
}

// plainName removes the brackets of a name that does not need them.
func plainName(name string) string {
	inner, ok := strings.CutPrefix(name, "[")
	if !ok {
		return name
	}
	inner = strings.TrimSuffix(inner, "]")
	first, _ := utf8.DecodeRuneInString(inner)
	if inner == "" || unicode.IsDigit(first) ||
		strings.ContainsFunc(inner, func(r rune) bool { return !isWordRune(r) }) {
		return name
	}
	return inner
}
