// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// A text EXPLAIN node line ends with its estimates, its measurements, or both:
// "Seq Scan on t  (cost=0.00..35.50 rows=2550 width=4) (actual time=0.010..0.200 rows=100 loops=1)".
var (
	textPlanCosts  = regexp.MustCompile(`\(cost=(\d+(?:\.\d+)?)\.\.(\d+(?:\.\d+)?) rows=(\d+) width=(\d+)\)`)
	textPlanActual = regexp.MustCompile(`\(actual ([^)]*)\)`)
	// Subplan headers such as "InitPlan 1 (returns $0)", "SubPlan 2" and "CTE recent" introduce child plans.
	textPlanHeader = regexp.MustCompile(`^(?:InitPlan|SubPlan) \d+\b|^CTE `)
)

// Scan nodes whose object after "on" is not a relation, besides the ones textPlanTarget reads before it consults this
// list.
var textPlanNonRelationScans = map[string]bool{
	"Table Function Scan": true, "CTE Scan": true, "Named Tuplestore Scan": true, "WorkTable Scan": true,
	"Custom Scan": true,
}

// Data-modifying nodes print the target relation after "on". The "Foreign" nodes are foreign scans that modify the
// remote table directly.
var textPlanModifyNodes = map[string]bool{
	"Insert": true, "Update": true, "Delete": true, "Merge": true,
	"Foreign Insert": true, "Foreign Update": true, "Foreign Delete": true,
}

// childArrow starts the line of every node below the top one.
const childArrow = "->  "

// textPlanFrame is a node whose properties and children may follow.
type textPlanFrame struct {
	row       int    // index in the rows
	propCol   int    // column of its properties and child arrows
	header    string // the subplan header its next deeper children belong to
	headerCol int
}

// textPlanLines splits a text plan into logical lines: a node line, a property line or a subplan header, each with the
// newlines its quoted node identifiers, SQL expressions and raw CTE headers hold.
func textPlanLines(text string) []string {
	var lines []string
	haveRoot := false
	for {
		end := strings.IndexByte(text, '\n')
		if end < 0 {
			return append(lines, text)
		}
		content := strings.TrimLeft(text[:end], " ")
		switch {
		case strings.TrimRight(content, " \t\r") == "":
		case !haveRoot || strings.HasPrefix(content, childArrow):
			haveRoot = true
			// Node types are fixed except for the raw Custom Scan provider name.
			nodeType := withoutNodeModes(strings.TrimPrefix(content, childArrow))
			if strings.HasPrefix(nodeType, "Custom Scan (") {
				_, content, _ = strings.Cut(nodeType, ") on ")
			}
			end = textPlanLineEnd(text, end-len(content), end, `"`)
		case strings.HasPrefix(content, "CTE "):
			// EXPLAIN prints the name raw, then its child arrow one level deeper. A truncated
			// header may end before the arrow. The delimiter itself is unescaped in a name.
			indent := text[:end-len(content)]
			child := strings.Index(text[end:], "\n"+indent+"  "+childArrow)
			if child < 0 {
				return append(lines, text)
			}
			end += child
		default:
			expr := textPlanExpression(content)
			end = textPlanLineEnd(text, end-len(expr), end, `'"`)
		}
		if end == len(text) {
			return append(lines, text)
		}
		lines = append(lines, text[:end])
		text = text[end+1:]
	}
}

// textPlanLineEnd extends the physical line ending at end through quoted spans.
func textPlanLineEnd(text string, start, end int, quotes string) int {
	for {
		offset := strings.IndexAny(text[start:end], quotes)
		if offset < 0 {
			return end
		}
		start = planQuoteEnd(text, start+offset)
		if start > end {
			next := strings.IndexByte(text[start:], '\n')
			if next < 0 {
				return len(text)
			}
			end = start + next
		}
	}
}

// textPlanExpression finds SQL that PostgreSQL deparses for a plan property. Other lines can print raw names,
// including the CTE section header and the list of conflict arbiter indexes.
func textPlanExpression(content string) string {
	key, value, ok := strings.Cut(content, ": ")
	if !ok {
		return ""
	}
	switch key {
	case "Output", "Order By", "Group Key", "Sort Key", "Presorted Key", "Hash Key", "Cache Key",
		"Window", "Function Call", "Table Function Call", "Remote SQL", "Relations":
		return value
	case "Sampling":
		// The method name before the arguments is printed raw.
		_, args, _ := strings.Cut(value, " (")
		return args
	}
	if isConditionKey(key) {
		return value
	}
	return ""
}

// ParseText reads a plan in PostgreSQL's text EXPLAIN format, as pg_stat_monitor and Aurora record it, into the
// rows of the plan table. The Node column keeps each node's label as recorded, without its indentation and child
// arrow. It never fails: a line it cannot place becomes a detail of the closest node, so a cut plan shows what it
// holds.
func ParseText(text string) []Row {
	return parseTextPlanLines(textPlanLines(text))
}

// ParseCutText is ParseText for a plan text its recorder cut, without the last line, which may hold a part of a node
// or a property. A text of one line keeps it.
func ParseCutText(text string) []Row {
	lines := textPlanLines(text)
	if len(lines) > 1 {
		lines = lines[:len(lines)-1]
	}
	return parseTextPlanLines(lines)
}

// parseTextPlanLines accepts a whole plan or a member starting with a child arrow.
func parseTextPlanLines(lines []string) []Row {
	var rows []Row
	var stack []textPlanFrame
	for _, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		content := strings.TrimLeft(line, " ")
		if content == "" {
			continue
		}
		col := len(line) - len(content)

		if len(rows) == 0 {
			label := strings.TrimPrefix(content, childArrow)
			rows = append(rows, parseTextNode(label, "", 1, 0, 0))
			stack = append(stack, textPlanFrame{
				row:     0,
				propCol: col + len(content) - len(label) + 2,
			})
			continue
		}

		for len(stack) > 1 && stack[len(stack)-1].propCol > col {
			stack = stack[:len(stack)-1]
		}
		top := &stack[len(stack)-1]

		if label, ok := strings.CutPrefix(content, childArrow); ok {
			parent := rows[top.row]
			var subplan string
			switch {
			case top.header != "" && col > top.headerCol:
				subplan = top.header
			case col <= top.propCol:
				top.header = "" // ordinary children follow the initplans
			}
			rows = append(rows, parseTextNode(label, subplan, len(rows)+1, parent.ID, parent.Depth+1))
			stack = append(stack, textPlanFrame{
				row:     len(rows) - 1,
				propCol: col + 6,
			})
			continue
		}

		if textPlanHeader.MatchString(content) {
			top.header, top.headerCol = content, col
			continue
		}
		addTextPlanProperty(&rows[top.row], content)
	}
	return rows
}

// parseTextNode reads one node line: label first, then optional estimates and measurements. subplan names the subplan
// the node heads, "" for an ordinary child. The Node column shows the label without its estimates and measurements,
// which have their own columns.
func parseTextNode(label, subplan string, id, parent, depth int) Row {
	label, suffix := cutTextPlanSuffix(label)
	label = strings.TrimRight(label, " ")
	row := Row{
		ID:           id,
		Parent:       parent,
		Depth:        depth,
		Node:         nodeLine(subplan, label),
		Relationship: subplan,
	}
	if suffix != "" {
		if m := textPlanCosts.FindStringSubmatch(suffix); m != nil {
			row.StartupCost, _ = strconv.ParseFloat(m[1], 64)
			row.TotalCost, _ = strconv.ParseFloat(m[2], 64)
			row.PlanRows = json.Number(m[3])
			row.Width, _ = strconv.ParseInt(m[4], 10, 64)
			row.Estimated = true
		}
		if m := textPlanActual.FindStringSubmatch(suffix); m != nil {
			row.Details = measuredPrefix + m[1]
		} else if strings.Contains(suffix, "(never executed)") {
			row.Details = measuredPrefix + "never executed"
		}
	}
	row.identity, row.Index, row.Relation = textPlanTarget(label)
	row.NodeType = textNodeType(row.identity.baseName())
	return row
}

// textNodeType maps a printed node name, without its modes and scan direction, back to the "Node Type" of a JSON
// plan, the reverse of nodeName, so that text and JSON plans report the same node types.
func textNodeType(name string) string {
	switch {
	case textPlanModifyNodes[name] && !strings.HasPrefix(name, "Foreign "):
		return "ModifyTable"
	case textPlanModifyNodes[name]:
		return "Foreign Scan"
	case strings.HasPrefix(name, "Custom Scan ("):
		return "Custom Scan"
	case name == "SetOp" || name == "HashSetOp" ||
		strings.HasPrefix(name, "SetOp ") || strings.HasPrefix(name, "HashSetOp "):
		return "SetOp"
	case strings.HasSuffix(name, " Join"):
		switch {
		case strings.HasPrefix(name, "Nested Loop "):
			return "Nested Loop"
		case strings.HasPrefix(name, "Merge "):
			return "Merge Join"
		case strings.HasPrefix(name, "Hash "):
			return "Hash Join"
		}
	}
	switch strings.TrimPrefix(strings.TrimPrefix(name, "Partial "), "Finalize ") {
	case "Aggregate", "GroupAggregate", "HashAggregate", "MixedAggregate":
		return "Aggregate"
	}
	return name
}

// textLineIdentity reads the node identity from a printed node line.
func textLineIdentity(line string) nodeIdentity {
	line = strings.TrimPrefix(strings.TrimLeft(line, " "), childArrow)
	line, _ = cutTextPlanSuffix(strings.TrimRight(line, " \t\r"))
	identity, _, _ := textPlanTarget(line)
	return identity
}

// textPlanTarget reads the node identity and the unquoted index and relation strings displayed in the table.
func textPlanTarget(line string) (identity nodeIdentity, index, relation string) {
	name, target, hasTarget := cutUnquoted(line, " on ")
	name, rawIndex, hasIndex := cutUnquoted(name, " using ")
	identity.name = name
	if hasIndex {
		parsed, _ := cutPlanIdentifier(rawIndex)
		identity.index, index = parsed.canonical, parsed.display
	}
	if !hasTarget {
		return identity, index, ""
	}
	object, rest := cutPlanIdentifier(target)
	base := identity.baseName()
	if base == "Bitmap Index Scan" {
		identity.index = object.canonical
		return identity, object.display, ""
	}
	switch base {
	case "Result", "Subquery Scan", "Values Scan":
		identity.alias = object.last
		return identity, index, ""
	}
	identity.alias = object.last
	if rest = strings.TrimLeft(rest, " "); rest != "" {
		identity.alias, _ = cutPlanIdentifierPart(rest)
	}
	// A bare Function Scan target can be the function or a ROWS FROM alias. Keep its
	// binding in both spellings so adding an explicit alias cannot change the fingerprint.
	if base == "Function Scan" {
		return identity, index, ""
	}
	identity.object = object.canonical
	if textPlanModifyNodes[base] || strings.HasSuffix(base, "Scan") && !textPlanNonRelationScans[base] {
		relation = object.display
	}
	return identity, index, relation
}

type planIdentifier struct {
	canonical string // quote ambiguous components
	display   string // preserve the unquoted table column
	last      string // implicit alias when the node has no explicit one
}

// cutPlanIdentifier reads a possibly qualified name and returns the suffix after it, which may hold an alias.
func cutPlanIdentifier(s string) (planIdentifier, string) {
	part, rest := cutPlanIdentifierPart(s)
	if !strings.HasPrefix(rest, ".") {
		return planIdentifier{canonical: quoteIdent(part), display: part, last: part}, rest
	}
	var canonical, display strings.Builder
	canonical.WriteString(quoteIdent(part))
	display.WriteString(part)
	for strings.HasPrefix(rest, ".") {
		part, rest = cutPlanIdentifierPart(rest[1:])
		canonical.WriteByte('.')
		canonical.WriteString(quoteIdent(part))
		display.WriteByte('.')
		display.WriteString(part)
	}
	return planIdentifier{canonical: canonical.String(), display: display.String(), last: part}, rest
}

// addTextPlanProperty files a "Key: value" line under conditions, output or details, keeping the recorded order.
func addTextPlanProperty(row *Row, line string) {
	key, value, ok := strings.Cut(line, ": ")
	if !ok || !isPropertyKey(key) {
		row.Details = joinPlanText(row.Details, line)
		return
	}
	switch {
	case isConditionKey(key):
		row.Conditions = joinPlanText(row.Conditions, line)
	case key == "Output":
		row.Output = joinPlanText(row.Output, value)
	default:
		row.Details = joinPlanText(row.Details, line)
	}
}

func joinPlanText(have, add string) string {
	if have == "" {
		return add
	}
	return have + "; " + add
}

// textPlanSuffixes start the estimates and measurements of a node line. PostgreSQL separates the costs with two
// spaces and the measurements with one; with costs off, a line can carry measurements alone.
var textPlanSuffixes = []string{"  (cost=", " (actual ", " (never executed)"}

// cutTextPlanSuffix splits a node label from its estimates and measurements.
func cutTextPlanSuffix(label string) (name, suffix string) {
	end := len(label)
	for _, marker := range textPlanSuffixes {
		if i := indexUnquoted(label, marker); i >= 0 && i < end {
			end = i
		}
	}
	return label[:end], label[end:]
}
