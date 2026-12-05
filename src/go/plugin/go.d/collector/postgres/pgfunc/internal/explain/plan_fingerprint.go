// SPDX-License-Identifier: GPL-3.0-or-later

package explain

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
// set, and its fingerprint stays while they are scanned alike.
//
// The children of an Append or Merge Append are partitions or union members. They count without their relation and
// index names, as a set. Scan bindings are local to each member, so adding an alike partition leaves
// the fingerprint unchanged while changing which input a join condition uses can distinguish two plans.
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

// Fingerprint returns the fingerprint of plan rows, from Plan.Rows or ParseText.
func Fingerprint(rows []Row) string {
	if len(rows) == 0 {
		return ""
	}
	shape, _ := planShape(rows, &scanBindings{prefix: "@r"}, nil)
	sum := sha256.Sum256(shape)
	return hex.EncodeToString(sum[:])[:fingerprintHexLength]
}

// planShape encodes a plan in its enclosing scan scope. When printed node sizes are supplied,
// it also totals the bytes charged to this subtree, counting alike Append members once at every level.
func planShape(rows []Row, root *scanBindings, nodeSizes []int) (json.RawMessage, int) {
	children := make(map[int][]int, len(rows))
	scopes := make([]*scanBindings, len(rows)+1)
	scopes[0] = root
	for i, row := range rows {
		children[row.Parent] = append(children[row.Parent], i)
		scope := scopes[row.Parent]
		if row.Parent != 0 && isAppendNode(rows[row.Parent-1].label.name) {
			scope = scope.member()
		}
		scope.bind(row.label.alias)
		scopes[row.ID] = scope
	}
	var encode func(i int) (json.RawMessage, int)
	encode = func(i int) (json.RawMessage, int) {
		row := rows[i]
		node := fingerprintNode{
			Name:         row.label.name,
			Relationship: normalizePlanExpr(row.Relationship, nil),
		}
		scope := scopes[row.ID]
		node.Conditions = normalizePredicates(row.Conditions, scope.normalizePredicate)
		if scope.outer == nil {
			node.Object, node.Index = row.label.object, row.label.index
		} else if row.label.baseName() == "Function Scan" {
			// JSON identifies the function independently of aliases and physical partitions.
			node.Object = row.label.object
		}
		isAppend := isAppendNode(row.label.name)
		var size int
		var charged pgsmMemberSet
		if nodeSizes != nil {
			size = nodeSizes[i]
			if isAppend {
				charged = make(pgsmMemberSet)
			}
		}
		for _, c := range children[row.ID] {
			child, childSize := encode(c)
			node.Children = append(node.Children, child)
			size += charged.charge(child, childSize)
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
		return data, size
	}
	return encode(0)
}

// Each Append member numbers its own scans and can reference scans in enclosing scopes.
// An input missing from the covered plan can be compared only within one predicate.
type scanBindings struct {
	outer  *scanBindings
	prefix string
	names  map[string]string
}

func (bindings *scanBindings) member() *scanBindings {
	return &scanBindings{outer: bindings, prefix: bindings.prefix + "m"}
}

func (bindings *scanBindings) bind(alias string) {
	if alias == "" || bindings.names[alias] != "" {
		return
	}
	if bindings.names == nil {
		bindings.names = make(map[string]string)
	}
	bindings.names[alias] = fmt.Sprintf("%s%d", bindings.prefix, len(bindings.names)+1)
}

func (bindings *scanBindings) normalizePredicate(s string) string {
	var unknown map[string]string
	resolve := func(name string) string {
		for scope := bindings; scope != nil; scope = scope.outer {
			if binding := scope.names[name]; binding != "" {
				return binding
			}
		}
		if unknown == nil {
			unknown = make(map[string]string)
		}
		if unknown[name] == "" {
			unknown[name] = fmt.Sprintf("@u%d", len(unknown)+1)
		}
		return unknown[name]
	}
	return collapseConstants(replaceConstants(s, resolve))
}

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

// pgsmFingerprintBudget is how much of a pg_stat_monitor plan its fingerprint covers, in bytes of plan text with its
// constants replaced (normalizePlanExpr): its first nodes, while they fit. pg_stat_monitor cuts plan text at
// PgsmPlanTextLimit bytes, so the plans of one statement for longer or shorter constants are cut after other nodes.
// They share the covered nodes while each text holds them and the line of the node after them whole: what the
// constants take beyond the one byte the budget counts for each, the names in Append members, and the members alike
// an earlier one, which the budget does not count, have the rest of the limit less that line.
const pgsmFingerprintBudget = 512

// PgsmFingerprintText returns the part of a pg_stat_monitor plan text its fingerprint covers: whole nodes, the first
// one always, while the text with its constants replaced stays within pgsmFingerprintBudget bytes. A member of an
// Append or Merge Append counts its shape (pgsmMemberShape) with its children, and a member alike an earlier one
// counts nothing, as the fingerprint counts it once: a new partition scanned like the others, or values that select
// other partitions scanned alike, leave the covered nodes alike.
//
// A cut text first loses its last line, which may hold a part of a node or a property, and its last node, which may
// have lost properties or children: whether all of it fits the budget is unknown. Only the top node, when it is the
// last, keeps its line.
func PgsmFingerprintText(text string, truncated bool) string {
	lines := textPlanLines(text)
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
		col     int           // of the node line's arrow
		members pgsmMemberSet // shapes charged to this Append or Merge Append
		counted bool          // its lines count toward the budget
	}
	var open []openNode
	outer := &scanBindings{prefix: "@r"} // scans already covered outside Append members
	size, end := 0, 0                    // end is the line after the last node that fits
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
			if node.counted && parent.members != nil {
				size += parent.members.charge(pgsmMemberShape(lines[start:], node.col, outer))
				node.counted = false // the shape counted the member's lines
			}
		}
		label := parsePlanLabel(lines[start])
		if node.counted && isAppendNode(label.name) {
			node.members = make(pgsmMemberSet)
		}
		open = append(open, node)

		if node.counted {
			// Count the printed layout and the physical object/index, with no charge for a scan alias.
			// In property lines every column qualifier occupies one byte regardless of its spelling.
			prefix := len(lines[start]) - len(strings.TrimPrefix(strings.TrimLeft(lines[start], " "), "->  "))
			size += prefix + len(label.physicalText()) + 1
			for _, line := range lines[start+1 : next] {
				size += len(normalizePlanExpr(line, func(string) string { return "r" })) + 1
			}
		}
		if size > pgsmFingerprintBudget && start > 0 {
			break // this node does not fit
		}
		if node.counted {
			outer.bind(label.alias)
		}
		end, start = next, next
	}
	return strings.Join(lines[:end], "\n")
}

// Including the printed size keeps the budget independent of member order when two
// structurally identical members have different lengths of recorded properties.
type pgsmMember struct {
	shape string
	size  int
}

type pgsmMemberSet map[pgsmMember]bool

func (members pgsmMemberSet) charge(shape json.RawMessage, size int) int {
	if members != nil {
		key := pgsmMember{shape: string(shape), size: size}
		if members[key] {
			return 0
		}
		members[key] = true
	}
	return size
}

// pgsmMemberShape uses the same structural identity as the final fingerprint to deduplicate members.
// The budget counts printed bytes, excluding physical names and qualifiers as before.
func pgsmMemberShape(lines []string, col int, outer *scanBindings) (json.RawMessage, int) {
	var sizes []int
	end := 0
	for _, line := range lines {
		content := strings.TrimLeft(line, " ")
		indent := len(line) - len(content)
		if end > 0 && indent <= col {
			break // a sibling, or a line of an ancestor
		}
		if end == 0 || isTextPlanNodeLine(line) {
			sizes = append(sizes, indent+len(parsePlanLabel(line).name)+1)
		} else {
			sizes[len(sizes)-1] += len(normalizePlanExpr(line, omitQualifier)) + 1
		}
		end++
	}
	return planShape(parseTextPlanLines(lines[:end]), outer.member(), sizes)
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

// PgsmPlanTextLimit is the most plan text pg_stat_monitor keeps, in bytes.
const PgsmPlanTextLimit = 1023
