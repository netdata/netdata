// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
	"cmp"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	hiddenValue = "?" // stands for a value that the reader must not see
	nullValue   = "NULL"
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
	negative := false
	for rest := query; rest != ""; {
		var t token
		switch t, rest = nextToken(rest); t.kind {
		case tokenSpace:
			continue
		case tokenWord:
			if strings.EqualFold(t.text, nullValue) {
				known[nullValue] = struct{}{}
			}
		case tokenString, tokenNumber:
			key := literalKey(t.text)
			known[key] = struct{}{}
			if negative && t.kind == tokenNumber {
				known["-"+key] = struct{}{}
			}
		}
		negative = t.text == "-"
	}
	return Literals{
		known: known,
	}
}

func (l Literals) shows(literal string) bool {
	return l.has(literalKey(literal))
}

// showsUnquoted is shows for a value that SQL Server writes without quotes, although the query text has them.
func (l Literals) showsUnquoted(value string) bool {
	if isNumber(value) {
		return l.shows(value)
	}
	return l.has("'" + value)
}

func (l Literals) has(key string) bool {
	if l.all {
		return true
	}
	_, ok := l.known[key]
	return ok
}

// literalKey makes a literal of the query text equal to the one SQL Server writes into the plan. The plan can add the N
// prefix, midnight to a date, a currency sign to money and zeros to a number, or write a number with an exponent.
func literalKey(literal string) string {
	if start := strings.IndexByte(literal, '\''); start >= 0 { // 'text', N'text' or {guid'text'}
		text := strings.TrimSuffix(strings.TrimSuffix(literal[start:], "}"), "'")
		if date, clock, ok := strings.Cut(text, " 00:00:00"); ok && strings.Trim(clock, ".0") == "" {
			return date
		}
		return text
	}
	return numberKey(literal)
}

// numberKey is the same for the same value: 1.2e+001, 12.00 and $12.
func numberKey(number string) string {
	digits := strings.TrimLeft(number, "$+-")
	sign := ""
	if strings.Contains(strings.TrimSuffix(number, digits), "-") {
		sign = "-"
	}
	if isHex(digits) {
		return sign + digits
	}
	if strings.ContainsAny(digits, "eE") {
		if value, err := strconv.ParseFloat(digits, 64); err == nil {
			digits = strconv.FormatFloat(value, 'f', -1, 64)
		}
	}
	if whole, fraction, ok := strings.Cut(digits, "."); ok {
		digits = strings.TrimSuffix(cmp.Or(whole, "0")+"."+strings.TrimRight(fraction, "0"), ".")
	}
	return sign + digits
}

func isNumber(text string) bool {
	unsigned := strings.TrimPrefix(text, "-")
	if unsigned == "" {
		return false
	}
	t, rest := nextToken(unsigned)
	return t.kind == tokenNumber && rest == ""
}

func isHex(number string) bool {
	return strings.HasPrefix(number, "0x") || strings.HasPrefix(number, "0X")
}

type tokenKind uint8

const (
	tokenUnknown tokenKind = iota
	tokenSpace
	tokenName   // [bracketed], or xmlReader
	tokenWord   // keyword, function, type or variable
	tokenNumber // 10, 10.5, .5, 1e3, 0x1F or $10.5
	tokenString // 'text', N'text' or {guid'text'}
	tokenCompare
	tokenSign // punctuation and the other operators
)

type token struct {
	kind tokenKind
	text string
}

// xmlReader is SQL Server's name for the rows that it reads from an XML value. It has no brackets.
const xmlReader = "XML Reader with XPath filter"

var (
	comparisons = []string{"<>", "<=", ">=", "!=", "!<", "!>", "=", "<", ">"} // longer ones first
	reMoney     = regexp.MustCompile(`^\$[-+]?\d`)
	reFraction  = regexp.MustCompile(`^\.\d`)
)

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
	case strings.HasPrefix(s, xmlReader+".["):
		return split(tokenName, len(xmlReader))
	case first == '\'':
		return split(tokenString, quotedEnd(s, 0, '\''))
	case (first == 'N' || first == 'n') && strings.HasPrefix(s[1:], "'"):
		return split(tokenString, quotedEnd(s, 1, '\''))
	case strings.HasPrefix(s, "{guid'"):
		if end := quotedEnd(s, len("{guid"), '\''); strings.HasPrefix(s[end:], "}") {
			return split(tokenString, end+1)
		}
	case first == '$' && reMoney.MatchString(s):
		return split(tokenNumber, numberEnd(s, 2))
	case unicode.IsDigit(first), reFraction.MatchString(s):
		return split(tokenNumber, numberEnd(s, size))
	case first != '$' && isWordRune(first):
		return split(tokenWord, endOf(s, isWordRune))
	case unicode.IsSpace(first):
		return split(tokenSpace, endOf(s, unicode.IsSpace))
	case strings.ContainsRune("(),.:+-*/%&|^~", first):
		return split(tokenSign, size)
	}
	for _, comparison := range comparisons {
		if strings.HasPrefix(s, comparison) {
			return split(tokenCompare, len(comparison))
		}
	}
	return split(tokenUnknown, size)
}

// endOf returns the end of the leading runes of s that belong together.
func endOf(s string, belongs func(rune) bool) int {
	if end := strings.IndexFunc(s, func(r rune) bool { return !belongs(r) }); end >= 0 {
		return end
	}
	return len(s)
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

// numberEnd returns the end of a number whose first digit, sign or both are before start.
func numberEnd(s string, start int) int {
	hex := isHex(s)
	for i, r := range s[start:] {
		previous := s[start+i-1]
		exponentSign := !hex && (r == '+' || r == '-') && (previous == 'e' || previous == 'E')
		if r != '.' && !exponentSign && !isWordRune(r) {
			return start + i
		}
	}
	return len(s)
}

func isWordRune(r rune) bool {
	return r == '_' || r == '@' || r == '#' || r == '$' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

var (
	conversions = []string{"cast", "convert", "convert_implicit", "try_cast", "try_convert"}

	dataTypes = []string{
		"bigint", "binary", "bit", "char", "date", "datetime", "datetime2", "datetimeoffset", "decimal", "float",
		"geography", "geometry", "hierarchyid", "image", "int", "json", "money", "nchar", "ntext", "numeric",
		"nvarchar", "real", "smalldatetime", "smallint", "smallmoney", "sql_variant", "sysname", "text", "time",
		"timestamp", "tinyint", "uniqueidentifier", "varbinary", "varchar", "vector", "xml",
	}
	reTypeSize = regexp.MustCompile(`^\((max|\d+(,\d+)?)\)`)

	// plainWords are the words that stand alone in an expression. A function has a parenthesis, a name has brackets.
	plainWords = []string{
		"and", "asc", "at", "between", "by", "case", "desc", "distinct", "else", "end", "escape", "group", "in", "is",
		"isfalseornull", "like", "not", "null", "or", "order", "then", "time", "when", "within", "zone",
		// parts of a date
		"day", "dayofyear", "hour", "iso_week", "microsecond", "millisecond", "minute", "month", "nanosecond",
		"quarter", "second", "tzoffset", "week", "weekday", "year",
		// window functions
		"cume_dist", "dense_rank", "i4_row_number", "ntile", "percent_rank", "rank", "row_number",
		"row_number_ignore_nulls",
	}

	// SQL Server itself writes NULL after these words: IS NULL, IS NOT NULL, CASE WHEN ... THEN NULL ELSE ... END.
	beforeNull = []string{"is", "not", "then", "else"}
)

// unquotedValues counts the values that SQL Server writes into an expression without quotes, such as the text in a
// sql_variant: [c]=Jane [Roe]. Nothing in the expression tells them from names, only the plan's list of its constants.
type unquotedValues map[string]int

func unquotedOf(constants []string) unquotedValues {
	values := make(unquotedValues)
	for _, constant := range constants {
		if constant != "" && !isLiteral(constant) {
			values[constant]++
		}
	}
	return values
}

// isLiteral says whether nextToken finds the end of a constant without help.
func isLiteral(constant string) bool {
	if constant == nullValue {
		return true
	}
	if inner, ok := strings.CutPrefix(constant, "("); ok {
		_, after, ok := parenthesizedNumber(inner)
		return ok && after == ""
	}
	t, rest := nextToken(constant)
	return rest == "" && (t.kind == tokenNumber || t.kind == tokenString)
}

// first returns the longest value that s starts with. It is not a part of a longer word.
func (u unquotedValues) first(s string) string {
	longest := ""
	for value := range u {
		if len(value) <= len(longest) || !strings.HasPrefix(s, value) {
			continue
		}
		last, _ := utf8.DecodeLastRuneInString(value)
		next, _ := utf8.DecodeRuneInString(s[len(value):])
		if !isWordRune(last) || !isWordRune(next) {
			longest = value
		}
	}
	return longest
}

// readableExpression shortens an expression of a plan. SQL Server writes every name in full and in brackets, such as
// [shop].[dbo].[orders].[status] as [o].[status]=(1), which becomes o.status = 1. The constants are the values in the
// expression as the plan lists them.
//
// It shows what it knows: names, functions, keywords, types and the values that literals allows. When something else is
// left, or a constant is not where it must be, a value could look like a name. Then the whole expression is hidden.
func readableExpression(expression string, constants []string, literals Literals) string {
	r := expressionReader{
		literals: literals,
		unquoted: unquotedOf(constants),
	}
	text, ok := r.read(expression)
	if !ok && !literals.all {
		return hiddenValue
	}
	return text
}

type expressionReader struct {
	literals Literals
	unquoted unquotedValues
	out      strings.Builder
	calls    []call // the open parentheses
	previous token  // that is not a space
}

type call struct {
	function string // empty for a parenthesis that only groups
	commas   int
}

func (r *expressionReader) read(expression string) (text string, ok bool) {
	ok = true
	missing := maps.Clone(r.unquoted)
	afterOperand := false // Something must be between two names or values.
	for rest := expression; rest != ""; {
		if value := r.unquoted.first(rest); value != "" {
			missing[value]--
			ok = ok && !afterOperand
			afterOperand = true
			r.writeValue(value, r.literals.showsUnquoted(value))
			r.previous = token{
				kind: tokenString,
				text: value,
			}
			rest = rest[len(value):]
			continue
		}
		var t token
		t, rest = nextToken(rest)
		previous := r.previous
		value := t.kind == tokenNumber || t.kind == tokenString
		operand := value || t.kind == tokenName || t.kind == tokenWord
		called := t.text == "(" && afterOperand && (previous.kind == tokenName || previous.kind == tokenWord)
		switch {
		case afterOperand && !called:
			ok = ok && !operand && t.text != "("
		case t.text == ".":
			ok = ok && previous.text == ")"
		case t.kind == tokenSpace:
			ok = ok && previous.text != "."
		}
		afterOperand = operand
		r.previous = t
		switch t.kind {
		case tokenName:
			rest = r.name(t.text, rest)
		case tokenString:
			r.writeValue(t.text, r.literals.shows(t.text))
		case tokenNumber:
			// The style of a conversion is 0 unless the query sets another one.
			defaultStyle := t.text == "0" && previous.text == "," && strings.HasPrefix(rest, ")") &&
				r.call().commas == 2 && slices.Contains(conversions, r.call().function)
			r.writeValue(t.text, defaultStyle || r.literals.shows(t.text))
		case tokenSpace:
			r.previous = previous
			beforeCompare := rest != "" && strings.IndexByte("=<>!", rest[0]) >= 0 && r.unquoted.first(rest) == ""
			if !beforeCompare && previous.kind != tokenCompare { // which brings its own spaces
				r.out.WriteString(t.text)
			}
		case tokenCompare:
			r.out.WriteString(" " + t.text + " ")
		case tokenWord:
			var known bool
			rest, known = r.word(t.text, previous, rest)
			ok = ok && known
		case tokenSign:
			function := ""
			if called {
				function = strings.ToLower(previous.text)
			}
			rest = r.sign(t.text, function, rest)
			afterOperand = r.previous.kind == tokenNumber // The constant had its own parentheses.
		default:
			r.out.WriteString(t.text)
			ok = false
		}
	}
	for _, count := range missing {
		ok = ok && count <= 0
	}
	return r.out.String(), ok
}

func (r *expressionReader) writeValue(text string, shown bool) {
	if !shown {
		text = hiddenValue
	}
	r.out.WriteString(text)
}

// call returns the innermost open parenthesis.
func (r *expressionReader) call() call {
	if len(r.calls) == 0 {
		return call{}
	}
	return r.calls[len(r.calls)-1]
}

// name writes the name that starts with the part first, and returns what follows it.
func (r *expressionReader) name(first, rest string) string {
	parts, rest := nameParts(first, rest)
	if after, ok := strings.CutPrefix(rest, " as ["); ok {
		alias, after := nextToken("[" + after)
		parts, rest = nameParts(alias.text, after)
	}
	r.out.WriteString(joinName(parts))
	return rest
}

// word writes a word and returns what follows it. It is not known when it could be a value.
func (r *expressionReader) word(text string, previous token, rest string) (after string, known bool) {
	word := strings.ToLower(text)
	if text == nullValue && !slices.Contains(beforeNull, strings.ToLower(previous.text)) {
		r.writeValue(text, r.literals.has(nullValue))
		return rest, true
	}
	r.out.WriteString(text)
	function := r.call().function
	switch {
	case word == "as":
		return rest, function == "try_cast" || function == "cast" || function == "parse" || function == "try_parse"
	case strings.EqualFold(previous.text, "as"),
		previous.text == "(" && slices.Contains(conversions, function) && !strings.HasSuffix(function, "cast"):
		size := reTypeSize.FindString(rest)
		r.out.WriteString(size)
		return rest[len(size):], slices.Contains(dataTypes, word)
	case strings.HasPrefix(rest, "("), // a function
		strings.HasPrefix(rest, ".["), // a table without brackets, such as OPENJSON_DEFAULT
		previous.text == ".",          // a method or a property
		strings.HasPrefix(text, "@"):
		return rest, true
	}
	return rest, slices.Contains(plainWords, word)
}

// sign writes a punctuation mark and returns what follows it. An opening parenthesis can belong to a function or type.
func (r *expressionReader) sign(text, function, rest string) string {
	switch text {
	case "(":
		// SQL Server puts constants into parentheses: (1), (-1).
		if number, after, ok := parenthesizedNumber(rest); ok && function == "" {
			r.writeValue(number, r.literals.shows(number))
			r.previous = token{
				kind: tokenNumber,
				text: number,
			}
			return after
		}
		r.calls = append(r.calls, call{
			function: function,
		})
	case ")":
		if len(r.calls) > 0 {
			r.calls = r.calls[:len(r.calls)-1]
		}
	case ",":
		if len(r.calls) > 0 {
			r.calls[len(r.calls)-1].commas++
		}
	}
	r.out.WriteString(text)
	return rest
}

// firstConversion returns the first conversion in an expression, with its arguments.
func firstConversion(expression string) string {
	start, end, open := -1, 0, 0
	for rest := expression; rest != ""; {
		var t token
		t, rest = nextToken(rest)
		begin := end
		end += len(t.text)
		switch {
		case start < 0:
			if slices.Contains(conversions, strings.ToLower(t.text)) && strings.HasPrefix(rest, "(") {
				start = begin
			}
		case t.text == "(":
			open++
		case t.text == ")":
			if open--; open == 0 {
				return expression[start:end]
			}
		}
	}
	return ""
}

// parenthesizedNumber splits rest, which follows an opening parenthesis, into a number with its sign and what follows
// the closing parenthesis.
func parenthesizedNumber(rest string) (number, after string, ok bool) {
	unsigned := strings.TrimPrefix(rest, "-")
	if unsigned == "" {
		return "", "", false
	}
	t, after := nextToken(unsigned)
	if t.kind != tokenNumber || !strings.HasPrefix(after, ")") {
		return "", "", false
	}
	return rest[:len(rest)-len(after)], after[1:], true
}

// nameParts returns the parts of a name that starts with the part first.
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
	if inner == "" || unicode.IsDigit(first) || first == '$' ||
		strings.ContainsFunc(inner, func(r rune) bool { return !isWordRune(r) }) {
		return name
	}
	return inner
}
