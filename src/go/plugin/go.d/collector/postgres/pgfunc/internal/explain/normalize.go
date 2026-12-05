// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"slices"
	"strings"
)

// A qualifierResolver returns the canonical name of a column's source. An empty name removes the qualifier.
type qualifierResolver func(string) string

func omitQualifier(string) string { return "" }

// normalizePlanExpr returns a plan expression the way its fingerprint covers it, the same for every value of the
// constants and parameters in it:
//   - each constant or parameter, with what PostgreSQL prints around it, becomes one "?": a quoted literal with its
//     cast ('-5'::integer, '2026-01-02 00:00:00'::timestamp without time zone, '{1,2}'::integer[]), a number, a
//     boolean, a NULL value (NULL::integer, not the NULL of IS NULL), $n, a parameter in parentheses with a cast (($1)::text), an ARRAY[...] of them, and an arithmetic
//     expression of them (($1 - $2)), an operator of them ('{"a": 1}'::jsonb ->> 'a'::text) or a function called
//     with them (lower($1), "App"."Norm"($1)), which a custom plan folds into one constant;
//   - casts of columns and other expressions stay, type modifiers included;
//   - the conjuncts of a condition "(a AND b)" are sorted, because the planner orders them by their estimated cost.
//
// A function called with named arguments (f(x => $1)) and a CASE over parameters stay, with each parameter a "?":
// their custom plans, which fold them, differ.
//
// The expression may hold several "Key: expression" conditions joined by "; ". The resolver handles column qualifiers
// independently from function and type qualifications. A nil resolver preserves the printed names.
func normalizePlanExpr(s string, resolve qualifierResolver) string {
	return normalizePredicates(s, func(predicate string) string {
		return collapseConstants(replaceConstants(predicate, resolve))
	})
}

func normalizePredicates(s string, normalize func(string) string) string {
	if s == "" {
		return ""
	}
	parts := splitPlanExpr(s, "; ")
	if parts == nil {
		return normalizePlanCondition(s, normalize)
	}
	for i, part := range parts {
		parts[i] = normalizePlanCondition(part, normalize)
	}
	return strings.Join(parts, "; ")
}

func normalizePlanCondition(s string, normalize func(string) string) string {
	var prefix string
	if key, expr, ok := strings.Cut(s, ": "); ok && isTextPlanKey(key) {
		prefix, s = key+": ", expr
	}
	if len(s) >= 2 && s[0] == '(' && s[len(s)-1] == ')' {
		if terms := splitPlanExpr(s[1:len(s)-1], " AND "); terms != nil {
			for i, term := range terms {
				terms[i] = normalize(term)
			}
			slices.Sort(terms)
			return prefix + "(" + strings.Join(terms, " AND ") + ")"
		}
	}
	return prefix + normalize(s)
}

// replaceConstants replaces quoted strings, numbers, booleans, NULL values and $n parameters with "?". Casts stay
// whole, type modifiers included, and so does the NULL of IS NULL and IS NOT NULL, a condition rather than a value.
func replaceConstants(s string, resolve qualifierResolver) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ':' && strings.HasPrefix(s[i:], "::"):
			end := skipCasts(s, i)
			b.WriteString(s[i:end])
			i = end
		case c == '\'' || (c == 'E' || c == 'e') && strings.HasPrefix(s[i+1:], "'"):
			if c != '\'' {
				i++ // escape-string prefix
			}
			i = planQuoteEnd(s, i)
			b.WriteByte('?')
		case c == '$' && i+1 < len(s) && isDigit(s[i+1]):
			i++
			for i < len(s) && isDigit(s[i]) {
				i++
			}
			b.WriteByte('?')
		case isDigit(c):
			i = skipNumber(s, i)
			b.WriteByte('?')
		case c == '"' || isIdentStart(c):
			end := skipPlanIdent(s, i)
			if qualifierAt(s, end) || strings.HasPrefix(s[end:], ".*") {
				value, after := qualifiedPlanExpr(s, i, end, strings.HasSuffix(b.String(), "COLLATE "), resolve)
				b.WriteString(value)
				i = after
				continue
			}
			if word := s[i:end]; word == "true" || word == "false" || word == "NULL" && !isNullTest(b.String()) {
				b.WriteByte('?') // a column of that name is printed quoted
			} else {
				b.WriteString(word)
			}
			i = end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

// qualifiedPlanExpr keeps SQL function and collation names. For a column it replaces the qualifier and
// retains the last component, so different columns or different inputs of a self-join stay distinct.
func qualifiedPlanExpr(s string, start, firstEnd int, collation bool, resolve qualifierResolver) (string, int) {
	last, end := start, firstEnd
	for qualifierAt(s, end) {
		last = end + 1
		end = skipPlanIdent(s, last)
	}
	if strings.HasPrefix(s[end:], ".*") {
		last, end = end+1, end+2
	}
	if resolve == nil || collation || strings.HasPrefix(s[end:], "(") {
		return s[start:end], end
	}
	qualifier := s[start : last-1]
	if firstEnd == last-1 && qualifier[0] == '"' {
		qualifier, _ = cutPlanIdentifierPart(qualifier)
	}
	if binding := resolve(qualifier); binding != "" {
		return binding + "." + s[last:end], end
	}
	return s[last:end], end
}

// isNullTest reports whether a NULL after prefix is the one of IS NULL or IS NOT NULL.
func isNullTest(prefix string) bool {
	return strings.HasSuffix(prefix, " IS ") || strings.HasSuffix(prefix, " IS NOT ")
}

// collapseConstants turns what PostgreSQL prints around the "?" of replaceConstants into one "?": casts, parentheses,
// ARRAY[...], arithmetic operators and function calls with nothing but them inside.
func collapseConstants(s string) string {
	out, _, _ := collapseGroup(s, 0, 0)
	return out
}

// collapseGroup rewrites s from i up to the byte end, or to the end of s when end is 0 or missing. It returns the
// rewritten text, the index after it and whether end closed it.
func collapseGroup(s string, i int, end byte) (out string, next int, closed bool) {
	var b strings.Builder
	nameStart := 0 // where the possibly qualified or quoted name written last starts in b
	for i < len(s) {
		c := s[i]
		switch {
		case c == end:
			return b.String(), i + 1, true
		case c == '?':
			b.WriteByte('?')
			i = skipCasts(s, i+1)
			nameStart = b.Len()
		case c == ':' && strings.HasPrefix(s[i:], "::"):
			// A cast of a column or an expression stays, type modifiers included.
			after := skipCasts(s, i)
			b.WriteString(s[i:after])
			i = after
			nameStart = b.Len()
		case c == '(' || c == '[':
			closing := byte(')')
			if c == '[' {
				closing = ']'
			}
			inner, after, innerClosed := collapseGroup(s, i+1, closing)
			prefix := b.String()
			name := prefix[nameStart:]
			if innerClosed && (c == '(' || name == "ARRAY") && constantGroup(name, inner) {
				b.Reset()
				b.WriteString(prefix[:nameStart])
				b.WriteByte('?')
				i = skipCasts(s, after)
				nameStart = b.Len()
				continue
			}
			b.WriteByte(c)
			b.WriteString(inner)
			if innerClosed {
				b.WriteByte(closing)
			}
			i = after
			nameStart = b.Len()
		case c == '"':
			after := planQuoteEnd(s, i)
			b.WriteString(s[i:after])
			i = after
		default:
			b.WriteByte(c)
			i++
			if c < 0x80 && !isIdentCont(c) && c != '.' {
				nameStart = b.Len()
			}
		}
	}
	return b.String(), i, false
}

// constantGroup recognizes value-only expressions after their nested calls, casts and operands
// have been normalized. PostgreSQL's deparser uses keywords between some built-in functions'
// arguments. Match their printed forms so a column in any operand stays in the fingerprint.
func constantGroup(name, args string) bool {
	if isConstantText(args) {
		return true
	}
	switch name {
	case "EXTRACT":
		// The field before FROM is a quoted or unquoted identifier naming a unit.
		end := skipPlanIdent(args, 0)
		return end > 0 && args[end:] == " FROM ?"
	case "POSITION":
		return args == "? IN ?"
	case "SUBSTRING":
		return args == "? FROM ?" || args == "? FROM ? FOR ?" || args == "? SIMILAR ? ESCAPE ?"
	case "OVERLAY":
		return args == "? PLACING ? FROM ?" || args == "? PLACING ? FROM ? FOR ?"
	case "TRIM":
		direction, operands, _ := strings.Cut(args, " ")
		return (direction == "BOTH" || direction == "LEADING" || direction == "TRAILING") &&
			(operands == "FROM ?" || operands == "? FROM ?")
	case "NORMALIZE":
		return args == "?, NFC" || args == "?, NFD" || args == "?, NFKC" || args == "?, NFKD"
	case "XMLEXISTS":
		return args == "? PASSING ?"
	}
	return false
}

// isConstantText reports whether text holds a "?" and nothing else but more of them, operators, commas and spaces.
func isConstantText(text string) bool {
	return strings.Contains(text, "?") && strings.Trim(text, "? ,+-*/<>=~!@#%^&|`") == ""
}

// castTypeWords continue a type name PostgreSQL prints in several words, such as "timestamp without time zone",
// "double precision", "character varying" and "interval day to second".
var castTypeWords = map[string]bool{
	"varying": true, "precision": true, "with": true, "without": true, "time": true, "zone": true,
	"year": true, "month": true, "day": true, "hour": true, "minute": true, "second": true, "to": true,
}

// skipCasts returns the index after the "::type" casts at s[i:], if any: a possibly qualified or quoted type name, the
// words of a type name in several words, type modifiers in parentheses and array brackets.
func skipCasts(s string, i int) int {
	for strings.HasPrefix(s[i:], "::") {
		i = skipTypeName(s, i+2)
		for {
			if i < len(s) && s[i] == '(' {
				if end := strings.IndexByte(s[i:], ')'); end >= 0 {
					i += end + 1
				}
			}
			if i >= len(s) || s[i] != ' ' {
				break
			}
			end := i + 1
			for end < len(s) && isIdentCont(s[end]) {
				end++
			}
			if !castTypeWords[s[i+1:end]] {
				break
			}
			i = end
		}
		for strings.HasPrefix(s[i:], "[]") {
			i += 2
		}
	}
	return i
}

// skipTypeName returns the index after the possibly qualified and quoted type name at s[i:].
func skipTypeName(s string, i int) int {
	for {
		i = skipPlanIdent(s, i)
		if !qualifierAt(s, i) {
			return i
		}
		i++
	}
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

// splitPlanExpr splits only between top-level expressions. A quoted separator or
// one inside a function argument belongs to the predicate. A cut group stays whole.
func splitPlanExpr(s, separator string) []string {
	if !strings.Contains(s, separator) {
		return nil
	}
	var parts []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '\'':
			i = planQuoteEnd(s, i) - 1
		case '(', '[':
			depth++
		case ')', ']':
			depth--
			if depth < 0 {
				return nil
			}
		default:
			if depth == 0 && strings.HasPrefix(s[i:], separator) {
				parts = append(parts, s[start:i])
				start = i + len(separator)
				i = start - 1
			}
		}
	}
	if depth != 0 || parts == nil {
		return nil
	}
	return append(parts, s[start:])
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

// qualifierAt reports whether s[i] is the dot between a qualifier and the name it qualifies.
func qualifierAt(s string, i int) bool {
	return i+1 < len(s) && s[i] == '.' && (isIdentStart(s[i+1]) || s[i+1] == '"')
}
