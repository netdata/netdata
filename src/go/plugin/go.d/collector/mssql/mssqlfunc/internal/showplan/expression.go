// SPDX-License-Identifier: GPL-3.0-or-later

package showplan

import (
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
	var previous token
	for rest := query; rest != ""; {
		t, after := nextQueryToken(rest)
		rest = after
		switch t.kind {
		case tokenWord:
			if strings.EqualFold(t.text, nullValue) {
				known[nullValue] = struct{}{}
			}
		case tokenString:
			if key := literalKey(t.text); key != "" {
				known[key] = struct{}{}
			}
		case tokenNumber:
			known[numberKey(t.text)] = struct{}{}
		case tokenSign:
			if t.text == "-" {
				// Consume the magnitude even when the sign is ambiguous. It cannot authorize a positive value.
				if number, tail := negativeLiteral(rest); number != "" {
					if unarySign(previous) {
						known["-"+numberKey(number)] = struct{}{}
					}
					t, rest = token{tokenNumber, number}, tail
				}
			}
		}
		previous = t
	}
	return Literals{known: known}
}

// nextQueryToken ignores comments and whitespace, including between a unary sign and its operand.
func nextQueryToken(s string) (token, string) {
	for s != "" {
		switch {
		case strings.HasPrefix(s, "--"):
			end := strings.IndexAny(s, "\r\n")
			if end < 0 {
				return token{}, ""
			}
			s = s[end:]
		case strings.HasPrefix(s, "/*"):
			s = afterComment(s[2:])
		case s[0] == '"':
			end := quotedEnd(s, 0, '"')
			return token{tokenName, s[:end]}, s[end:]
		default:
			t, after := nextToken(s)
			if t.kind != tokenSpace {
				return t, after
			}
			s = after
		}
	}
	return token{}, ""
}

// Parentheses can group a single literal or a larger expression. Only the first has a known signed value.
func negativeLiteral(s string) (string, string) {
	t, rest := nextQueryToken(s)
	open := 0
	for t.text == "(" || t.text == "+" {
		if t.text == "(" {
			open++
		}
		t, rest = nextQueryToken(rest)
	}
	if t.kind != tokenNumber {
		return "", s
	}
	for range open {
		end, after := nextQueryToken(rest)
		if end.text != ")" {
			return "", s
		}
		rest = after
	}
	return t.text, rest
}

// A minus after an operand can be subtraction. Only infer a negative literal in an unambiguous position.
func unarySign(previous token) bool {
	switch previous.kind {
	case tokenCompare:
		return true
	case tokenSign:
		return previous.text != ")" && previous.text != "." && previous.text != "-"
	case tokenWord:
		switch strings.ToLower(previous.text) {
		case "select", "then", "else", "when", "between", "and", "or", "return", "by", "distinct", "top":
			return true
		}
	}
	return previous == (token{})
}

// SQL Server allows nested block comments.
func afterComment(s string) string {
	for depth := 1; len(s) > 0; {
		switch {
		case strings.HasPrefix(s, "/*"):
			depth++
			s = s[2:]
		case strings.HasPrefix(s, "*/"):
			depth--
			s = s[2:]
			if depth == 0 {
				return s
			}
		default:
			s = s[1:]
		}
	}
	return ""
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

// SQL Server can add an N or GUID prefix. The contents must match exactly. A date-like string can be plain text.
func literalKey(literal string) string {
	if start := strings.IndexByte(literal, '\''); start >= 0 {
		quoted := strings.TrimSuffix(literal[start:], "}")
		// In a truncated string the last quote may be the second half of an escaped pair.
		if len(quoted) < 2 || !strings.HasSuffix(quoted, "'") || strings.Count(quoted, "'")%2 != 0 {
			return ""
		}
		return quoted[:len(quoted)-1]
	}
	return numberKey(literal)
}

// Compare exact decimal coefficients and powers of ten. A float conversion can round a different value to a
// known one, including underflow to zero. Never expand an exponent supplied as sql_variant text.
func numberKey(number string) string {
	digits := strings.TrimLeft(number, "$+-")
	sign := ""
	if strings.Contains(strings.TrimSuffix(number, digits), "-") {
		sign = "-"
	}
	if isHex(digits) {
		return sign + digits
	}
	var exponent int64
	if i := strings.IndexAny(digits, "eE"); i >= 0 {
		power, err := strconv.ParseInt(digits[i+1:], 10, 32)
		if err != nil {
			return number // Only an identical spelling could match.
		}
		digits, exponent = digits[:i], power
	}
	if whole, fraction, ok := strings.Cut(digits, "."); ok {
		digits = whole + fraction
		exponent -= int64(len(fraction))
	}
	digits = strings.TrimLeft(digits, "0")
	if digits == "" {
		return sign + "0"
	}
	coefficient := strings.TrimRight(digits, "0")
	exponent += int64(len(digits) - len(coefficient))
	if exponent == 0 {
		return sign + coefficient
	}
	return sign + coefficient + "e" + strconv.FormatInt(exponent, 10)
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
	reNumber    = regexp.MustCompile(`^(?:0[xX][0-9a-fA-F]*|(?:\$[-+]?)?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][-+]?[0-9]+)?)`)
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
	case first == '$' || first == '.' || first >= '0' && first <= '9':
		if number := reNumber.FindString(s); number != "" {
			return split(tokenNumber, len(number))
		}
		if first == '.' {
			return split(tokenSign, size)
		}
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

// SQL Server can write a sql_variant as [c]=Jane [Roe]. Only the list of constants distinguishes the text from
// names. Index their prefixes once so matching one token never scans every constant in the expression.
type unquotedValues struct {
	next   map[prefixByte]int
	counts map[int]int
}

type prefixByte struct {
	prefix int
	b      byte
}

func unquotedOf(constants []string) unquotedValues {
	var u unquotedValues
	for _, value := range constants {
		if value == "" || isLiteral(value) {
			continue
		}
		if u.next == nil {
			u.next = make(map[prefixByte]int)
			u.counts = make(map[int]int)
		}
		prefix := 0
		for i := 0; i < len(value); i++ {
			key := prefixByte{prefix, value[i]}
			id := u.next[key]
			if id == 0 {
				id = len(u.next) + 1
				u.next[key] = id
			}
			prefix = id
		}
		u.counts[prefix]++
	}
	return u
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

// first finds the longest matching constant. One extra pass over the input allows lookahead for shared
// prefixes. Overlapping near matches that would require repeated rescans make the expression ambiguous.
func (u unquotedValues) first(s string, lookahead *int, wholeWord bool) (value string, id int) {
	prefix := 0
	for i := 0; i < len(s); i++ {
		prefix = u.next[prefixByte{prefix, s[i]}]
		if prefix == 0 {
			break
		}
		*lookahead--
		if *lookahead < 0 {
			break
		}
		if _, ok := u.counts[prefix]; !ok {
			continue
		}
		if wholeWord {
			last, _ := utf8.DecodeLastRuneInString(s[:i+1])
			next, _ := utf8.DecodeRuneInString(s[i+1:])
			if isWordRune(last) && isWordRune(next) {
				continue
			}
		}
		value, id = s[:i+1], prefix
	}
	return value, id
}

// mayContain also checks inside names and words. Conversion warnings have no list of their own constants.
func (u unquotedValues) mayContain(s string) bool {
	if len(u.next) == 0 {
		return false
	}
	lookahead := len(s)
	for i := 0; i < len(s); i++ {
		if _, id := u.first(s[i:], &lookahead, false); id != 0 || lookahead < 0 {
			return true
		}
	}
	return false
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
	lookahead := 2 * len(expression)
	afterOperand := false // Something must be between two names or values.
	for rest := expression; rest != ""; {
		value, id := r.unquoted.first(rest, &lookahead, true)
		if lookahead < 0 {
			return expression, false
		}
		if id != 0 {
			r.unquoted.counts[id]--
			ok = ok && !afterOperand
			afterOperand = true
			r.writeValue(value, r.literals.showsUnquoted(value))
			r.previous = token{kind: tokenString, text: value}
			rest = rest[len(value):]
			continue
		}
		var t token
		previous := r.previous
		t, rest = nextToken(rest)
		// In a warning or conversion the sign can be outside parentheses and absent from the Const list.
		if t.text == "-" && unarySign(previous) {
			if unsigned := strings.TrimLeftFunc(rest, unicode.IsSpace); unsigned != "" {
				if number, after := nextToken(unsigned); number.kind == tokenNumber {
					t, rest = token{tokenNumber, "-" + number.text}, after
				}
			}
		}
		isValue := t.kind == tokenNumber || t.kind == tokenString
		operand := isValue || t.kind == tokenName || t.kind == tokenWord
		called := t.text == "(" && afterOperand && (previous.kind == tokenName || previous.kind == tokenWord)
		switch {
		case previous.text == ".":
			ok = ok && (t.kind == tokenWord || t.kind == tokenName)
		case t.text == ".":
			ok = ok && (previous.text == ")" || previous.kind == tokenName || previous.kind == tokenWord)
		case afterOperand && !called:
			ok = ok && !operand && t.text != "("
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
			beforeCompare := rest != "" && strings.IndexByte("=<>!", rest[0]) >= 0
			if beforeCompare {
				_, id := r.unquoted.first(rest, &lookahead, true)
				beforeCompare = id == 0
			}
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
	for _, count := range r.unquoted.counts {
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
	if strings.HasPrefix(rest, " as [") {
		alias, after := nextToken(rest[len(" as "):])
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
