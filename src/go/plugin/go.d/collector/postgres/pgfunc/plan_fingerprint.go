// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// A plan fingerprint identifies the shape and conditions of a plan. It covers each node's name (with its join type,
// strategy, parallel and scan direction), the object it reads, the index it uses, the subplan it belongs to and its
// condition expressions in a form the values of the statement do not change (normalizePlanExpr). Costs, estimates,
// output lists, aliases and other details do not count, so the plans one statement gets for different values share a
// fingerprint: custom plans, which hold the values as constants, and the generic plan, which holds parameters.
//
// Values still change the fingerprint when the planner uses them to change the plan: a partitioned table pruned to the
// one partition the values select (or to none) has no Append, and a condition the values simplify (a boolean column
// compared with true is the column alone) reads otherwise. Pruned to several partitions, the plan reads them as a
// set, and its fingerprint stays while they are scanned alike. A text plan (parseTextPlan) breaks its lines inside a
// value that holds a newline, so such a value changes the fingerprint too.
//
// The children of an Append or Merge Append are partitions or union members. They count without their relation and
// index names and their column qualifiers, as a set, so a new partition scanned like the others leaves the
// fingerprint unchanged, while a partition scanned another way changes it.
//
// Fingerprints compare only plans of one source: JSON and text EXPLAIN output name the same plan differently.

// fingerprintHexLength is the number of hex digits kept from the SHA-256 digest: 64 bits.
const fingerprintHexLength = 16

// fingerprintNode is the part of a plan node a fingerprint covers.
type fingerprintNode struct {
	Name         string            `json:"n"`
	Object       string            `json:"o,omitempty"`
	Index        string            `json:"i,omitempty"`
	Relationship string            `json:"r,omitempty"`
	Conditions   string            `json:"c,omitempty"`
	Children     []json.RawMessage `json:"k,omitempty"`
}

// planFingerprint returns the fingerprint of plan rows, from planRows or parseTextPlan.
func planFingerprint(rows []planRow) string {
	if len(rows) == 0 {
		return ""
	}
	children := make(map[int][]int, len(rows))
	for i, row := range rows {
		children[row.parent] = append(children[row.parent], i)
	}
	var encode func(i int, member bool) json.RawMessage
	encode = func(i int, member bool) json.RawMessage {
		row := rows[i]
		name, object, index := fingerprintLabel(row.node)
		node := fingerprintNode{
			Name:         name,
			Relationship: normalizePlanExpr(row.relationship, false),
			Conditions:   normalizePlanExpr(row.conditions, member),
		}
		if !member {
			node.Object, node.Index = object, index
		}
		isAppend := isAppendNode(name)
		for _, c := range children[row.id] {
			node.Children = append(node.Children, encode(c, member || isAppend))
		}
		if isAppend {
			slices.SortFunc(node.Children, func(a, b json.RawMessage) int { return bytes.Compare(a, b) })
			node.Children = slices.CompactFunc(
				node.Children,
				func(a, b json.RawMessage) bool { return bytes.Equal(a, b) },
			)
		}
		data, err := json.Marshal(node)
		if err != nil {
			panic(fmt.Sprintf("encoding a plan fingerprint node: %v", err)) // strings and raw JSON always encode
		}
		return data
	}
	sum := sha256.Sum256(encode(0, false))
	return hex.EncodeToString(sum[:])[:fingerprintHexLength]
}

// fingerprintLabel reads the node name, the object after "on" without its alias, and the index after "using" from a
// node line, which planRows builds from JSON and parseTextPlan keeps as recorded.
func fingerprintLabel(line string) (name, object, index string) {
	content := strings.TrimPrefix(strings.TrimLeft(line, " "), "->  ")
	label, _ := cutTextPlanSuffix(content)
	name, target, hasTarget := cutUnquoted(label, " on ")
	name, index, hasIndex := cutUnquoted(name, " using ")
	if hasTarget {
		object = textPlanIdentifier(target)
	}
	if hasIndex {
		index = textPlanIdentifier(index)
	}
	return name, object, index
}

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
// The expression may hold several "Key: expression" conditions joined by "; ". With unqualified, it also drops the
// qualifiers of column references, which name each partition differently.
func normalizePlanExpr(s string, unqualified bool) string {
	parts := strings.Split(collapseConstants(replaceConstants(s, unqualified)), "; ")
	for i, part := range parts {
		if key, expr, ok := strings.Cut(part, ": "); ok {
			parts[i] = key + ": " + sortConjuncts(expr)
		} else {
			parts[i] = sortConjuncts(part)
		}
	}
	return strings.Join(parts, "; ")
}

// replaceConstants replaces quoted strings, numbers, booleans, NULL values and $n parameters with "?". Casts stay
// whole, type modifiers included, and so does the NULL of IS NULL and IS NOT NULL, a condition rather than a value.
func replaceConstants(s string, unqualified bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == ':' && strings.HasPrefix(s[i:], "::"):
			end := skipCasts(s, i)
			b.WriteString(s[i:end])
			i = end
		case c == '\'':
			i = skipQuoted(s, i, '\'')
			b.WriteByte('?')
		case c == '"':
			end := skipQuoted(s, i, '"')
			if unqualified && qualifierAt(s, end) {
				i = end + 1
				continue
			}
			b.WriteString(s[i:end])
			i = end
		case c == '$' && i+1 < len(s) && isDigit(s[i+1]):
			i++
			for i < len(s) && isDigit(s[i]) {
				i++
			}
			b.WriteByte('?')
		case isDigit(c):
			i = skipNumber(s, i)
			b.WriteByte('?')
		case isIdentStart(c):
			end := i + 1
			for end < len(s) && isIdentCont(s[end]) {
				end++
			}
			if unqualified && qualifierAt(s, end) {
				i = end + 1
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
			if innerClosed && isConstantText(inner) {
				// A function called with constants counts as one: a custom plan folds an immutable one.
				prefix := b.String()
				if c == '(' || prefix[nameStart:] == "ARRAY" {
					b.Reset()
					b.WriteString(prefix[:nameStart])
					b.WriteByte('?')
					i = skipCasts(s, after)
					nameStart = b.Len()
					continue
				}
			}
			b.WriteByte(c)
			b.WriteString(inner)
			if innerClosed {
				b.WriteByte(closing)
			}
			i = after
			nameStart = b.Len()
		case c == '"':
			after := skipQuoted(s, i, '"')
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
		if i < len(s) && s[i] == '"' {
			i = skipQuoted(s, i, '"')
		} else {
			for i < len(s) && isIdentCont(s[i]) {
				i++
			}
		}
		if !qualifierAt(s, i) {
			return i
		}
		i++
	}
}

// sortConjuncts sorts the conjuncts of a condition "(a AND b AND c)".
func sortConjuncts(expr string) string {
	if len(expr) < 2 || expr[0] != '(' || expr[len(expr)-1] != ')' {
		return expr
	}
	inner := expr[1 : len(expr)-1]
	var conjuncts []string
	depth, start := 0, 0
	for i := 0; i < len(inner); i++ {
		switch inner[i] {
		case '"':
			i = skipQuoted(inner, i, '"') - 1
		case '(', '[':
			depth++
		case ')', ']':
			if depth--; depth < 0 {
				return expr // the parentheses do not enclose the whole condition
			}
		case ' ':
			if depth == 0 && strings.HasPrefix(inner[i:], " AND ") {
				conjuncts = append(conjuncts, inner[start:i])
				start = i + len(" AND ")
				i = start - 1
			}
		}
	}
	if depth != 0 || conjuncts == nil {
		return expr
	}
	conjuncts = append(conjuncts, inner[start:])
	slices.Sort(conjuncts)
	return "(" + strings.Join(conjuncts, " AND ") + ")"
}

// skipQuoted returns the index after the quoted text starting at s[start], where a doubled quote is part of the text.
// An unterminated quote runs to the end.
func skipQuoted(s string, start int, quote byte) int {
	for i := start + 1; i < len(s); i++ {
		if s[i] != quote {
			continue
		}
		if i+1 < len(s) && s[i+1] == quote {
			i++
			continue
		}
		return i + 1
	}
	return len(s)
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

// pgsmFingerprintBudget is how much of a pg_stat_monitor plan its fingerprint covers, in bytes of plan text with its
// constants replaced (normalizePlanExpr): its first nodes, while they fit. pg_stat_monitor cuts plan text at
// pgsmPlanTextLimit bytes, so the plans of one statement for longer or shorter constants are cut after other nodes.
// They share the covered nodes while each text holds them and the line of the node after them whole: what the
// constants take beyond the one byte the budget counts for each, the names in Append members, and the members alike
// an earlier one, which the budget does not count, have the rest of the limit less that line.
const pgsmFingerprintBudget = 512

// pgsmFingerprintText returns the part of a pg_stat_monitor plan text its fingerprint covers: whole nodes, the first
// one always, while the text with its constants replaced stays within pgsmFingerprintBudget bytes. A member of an
// Append or Merge Append counts its shape (pgsmMemberShape) with its children, and a member alike an earlier one
// counts nothing, as the fingerprint counts it once: a new partition scanned like the others, or values that select
// other partitions scanned alike, leave the covered nodes alike.
//
// A cut text first loses its last line, which may hold a part of a node or a property, and its last node, which may
// have lost properties or children: whether all of it fits the budget is unknown. Only the top node, when it is the
// last, keeps its line.
func pgsmFingerprintText(text string, truncated bool) string {
	lines := strings.Split(text, "\n")
	if truncated {
		lines = lines[:len(lines)-1]
		last := 0
		for i := 1; i < len(lines); i++ {
			if isTextPlanNodeLine(lines[i]) {
				last = i
			}
		}
		lines = lines[:min(max(last, 1), len(lines))]
	}

	type openNode struct {
		col     int             // of the node line's arrow
		members map[string]bool // of an Append or Merge Append: the shapes of its members so far
		counted bool            // its lines count toward the budget
	}
	var open []openNode
	size, end := 0, 0 // end is the line after the last node that fits
	for start := 0; start < len(lines); {
		next := start + 1
		for next < len(lines) && !isTextPlanNodeLine(lines[next]) {
			next++
		}
		node := openNode{
			col:     len(lines[start]) - len(strings.TrimLeft(lines[start], " ")),
			counted: true,
		}
		if start > 0 {
			for len(open) > 1 && open[len(open)-1].col >= node.col {
				open = open[:len(open)-1]
			}
			parent := open[len(open)-1]
			node.counted = parent.counted
			if parent.members != nil {
				shape := pgsmMemberShape(lines[start:], node.col)
				if node.counted && !parent.members[shape] {
					size += len(shape)
				}
				parent.members[shape] = true
				node.counted = false // the shape counted the member's lines
			}
		}
		if name, _, _ := fingerprintLabel(lines[start]); isAppendNode(name) {
			node.members = make(map[string]bool)
		}
		open = append(open, node)

		if node.counted {
			for _, line := range lines[start:next] {
				size += len(normalizePlanExpr(line, false)) + 1
			}
		}
		if size > pgsmFingerprintBudget && start > 0 {
			break // this node does not fit
		}
		end, start = next, next
	}
	return strings.Join(lines[:end], "\n")
}

// pgsmMemberShape returns what the fingerprint covers of the Append member whose node line, with its arrow at col,
// starts lines: the lines of the member and its children, without the names of relations and indexes and the
// qualifiers of columns, with constants replaced. Partitions scanned alike have one shape.
func pgsmMemberShape(lines []string, col int) string {
	var b strings.Builder
	for i, line := range lines {
		content := strings.TrimLeft(line, " ")
		indent := len(line) - len(content)
		if i > 0 && indent <= col {
			break // a sibling, or a line of an ancestor
		}
		if i == 0 || isTextPlanNodeLine(line) {
			name, _, _ := fingerprintLabel(line)
			b.WriteString(line[:indent] + name)
		} else {
			b.WriteString(normalizePlanExpr(line, true))
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// isTextPlanNodeLine reports whether a line of a text plan starts a node below the top one.
func isTextPlanNodeLine(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " "), "->  ")
}

// isAppendNode reports whether a node name, as fingerprintLabel reads it, is an Append or Merge Append: a node whose
// children are partitions or union members.
func isAppendNode(name string) bool {
	base := strings.TrimPrefix(strings.TrimPrefix(name, "Parallel "), "Async ")
	return base == "Append" || base == "Merge Append"
}

// renderPlanText writes a JSON plan the way psql prints a text plan with costs: each node with its estimates, then
// its conditions and details. Output lists are left out.
func renderPlanText(root *planNode) string {
	var b strings.Builder
	var walk func(n *planNode, arrowCol int)
	walk = func(n *planNode, arrowCol int) {
		propCol := 2
		if arrowCol >= 0 {
			b.WriteString(strings.Repeat(" ", arrowCol))
			b.WriteString("->  ")
			propCol = arrowCol + 6
		}
		b.WriteString(nodeLabel(n))
		rows, ok := n.fields["Plan Rows"].(json.Number)
		if !ok {
			rows = "0"
		}
		fmt.Fprintf(&b, "  (cost=%.2f..%.2f rows=%s width=%.0f)\n",
			n.number("Startup Cost"), n.number("Total Cost"), rows, n.number("Plan Width"))
		conditions, details := nodeProperties(n)
		for _, prop := range slices.Concat(conditions, details) {
			b.WriteString(strings.Repeat(" ", propCol))
			b.WriteString(prop)
			b.WriteByte('\n')
		}
		for _, child := range n.children {
			if name := child.text("Subplan Name"); name != "" {
				b.WriteString(strings.Repeat(" ", propCol))
				b.WriteString(name)
				b.WriteByte('\n')
				walk(child, propCol+2)
				continue
			}
			walk(child, propCol)
		}
	}
	walk(root, -1)
	return strings.TrimSuffix(b.String(), "\n")
}
