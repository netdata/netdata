// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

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

// Scan nodes whose object after "on" is not a relation.
var textPlanNonRelationScans = map[string]bool{
	"Function Scan": true, "Table Function Scan": true, "Values Scan": true, "CTE Scan": true,
	"Named Tuplestore Scan": true, "WorkTable Scan": true, "Subquery Scan": true, "Custom Scan": true,
	"Result": true,
}

// Data-modifying nodes print the target relation after "on". The "Foreign" nodes are foreign scans that modify the
// remote table directly.
var textPlanModifyNodes = map[string]bool{
	"Insert": true, "Update": true, "Delete": true, "Merge": true,
	"Foreign Insert": true, "Foreign Update": true, "Foreign Delete": true,
}

// textPlanFrame is a node whose properties and children may follow.
type textPlanFrame struct {
	row       int    // index in the rows
	propCol   int    // column of its properties and child arrows
	header    string // the subplan header its next deeper children belong to
	headerCol int
}

// textPlanLines preserves newlines in quoted node identifiers, SQL expressions and raw CTE headers.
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
		case !haveRoot || strings.HasPrefix(content, "->  "):
			haveRoot = true
			// Node types are fixed except for the raw Custom Scan provider name.
			nodeType := strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(content, "->  "), "Parallel "), "Async ")
			if strings.HasPrefix(nodeType, "Custom Scan (") {
				_, content, _ = strings.Cut(nodeType, ") on ")
			}
			end = textPlanLineEnd(text, end-len(content), end, `"`)
		case strings.HasPrefix(content, "CTE "):
			// EXPLAIN prints the name raw, then its child arrow one level deeper. A truncated
			// header may end before the arrow. The delimiter itself is unescaped in a name.
			indent := text[:end-len(content)]
			child := strings.Index(text[end:], "\n"+indent+"  ->  ")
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

// parseTextPlan reads a plan in PostgreSQL's text EXPLAIN format, as pg_stat_monitor and Aurora record it, into the
// rows of the plan table. The Node column keeps each node line as recorded. It never fails: a line it cannot place
// becomes a detail of the closest node, so a cut plan shows what it holds.
func parseTextPlan(text string) []planRow {
	return parseTextPlanLines(textPlanLines(text))
}

// parseTextPlanLines accepts a whole plan or a member starting with a child arrow.
func parseTextPlanLines(lines []string) []planRow {
	var rows []planRow
	var stack []textPlanFrame
	for _, line := range lines {
		line = strings.TrimRight(line, " \t\r")
		content := strings.TrimLeft(line, " ")
		if content == "" {
			continue
		}
		col := len(line) - len(content)

		if len(rows) == 0 {
			label := strings.TrimPrefix(content, "->  ")
			rows = append(rows, textPlanNode(line, label, 1, 0, 0))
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

		if label, ok := strings.CutPrefix(content, "->  "); ok {
			parent := rows[top.row]
			row := textPlanNode(line, label, len(rows)+1, parent.id, parent.depth+1)
			switch {
			case top.header != "" && col > top.headerCol:
				row.relationship = top.header
			case col <= top.propCol:
				top.header = "" // ordinary children follow the initplans
			}
			rows = append(rows, row)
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

// textPlanNode reads one node line: label first, then optional estimates and measurements.
func textPlanNode(line, label string, id, parent, depth int) planRow {
	row := planRow{
		id:     id,
		parent: parent,
		depth:  depth,
		node:   line,
	}
	label, suffix := cutTextPlanSuffix(label)
	if suffix != "" {
		if m := textPlanCosts.FindStringSubmatch(suffix); m != nil {
			row.startupCost, _ = strconv.ParseFloat(m[1], 64)
			row.totalCost, _ = strconv.ParseFloat(m[2], 64)
			row.rows = json.Number(m[3])
			row.width, _ = strconv.ParseInt(m[4], 10, 64)
			row.estimated = true
		}
		if m := textPlanActual.FindStringSubmatch(suffix); m != nil {
			row.details = "Actual: " + m[1]
		} else if strings.Contains(suffix, "(never executed)") {
			row.details = "Actual: never executed"
		}
	}
	row.label, row.index, row.relation = textPlanTarget(label)
	row.nodeType = strings.TrimSuffix(row.label.name, " Backward")
	return row
}

// parsePlanLabel reads the semantic label from a printed node line.
func parsePlanLabel(line string) planLabel {
	line = strings.TrimPrefix(strings.TrimLeft(line, " "), "->  ")
	line, _ = cutTextPlanSuffix(strings.TrimRight(line, " \t\r"))
	label, _, _ := textPlanTarget(line)
	return label
}

// textPlanTarget reads the semantic label and the unquoted index and relation strings displayed in the table.
func textPlanTarget(line string) (label planLabel, index, relation string) {
	name, target, hasTarget := cutUnquoted(line, " on ")
	name, rawIndex, hasIndex := cutUnquoted(name, " using ")
	label.name = name
	if hasIndex {
		parsed, _ := cutPlanIdentifier(rawIndex)
		label.index, index = parsed.canonical, parsed.display
	}
	if !hasTarget {
		return label, index, ""
	}
	object, rest := cutPlanIdentifier(target)
	base := label.baseName()
	if base == "Bitmap Index Scan" {
		label.index = object.canonical
		return label, object.display, ""
	}
	switch base {
	case "Result", "Subquery Scan", "Values Scan":
		label.alias = object.last
		return label, index, ""
	}
	label.alias = object.last
	if rest = strings.TrimLeft(rest, " "); rest != "" {
		label.alias, _ = cutPlanIdentifierPart(rest)
	}
	// A bare Function Scan target can be the function or a ROWS FROM alias. Keep its
	// binding in both spellings so adding an explicit alias cannot change the fingerprint.
	if base == "Function Scan" {
		return label, index, ""
	}
	label.object = object.canonical
	if textPlanModifyNodes[base] || strings.HasSuffix(base, "Scan") && !textPlanNonRelationScans[base] {
		relation = object.display
	}
	return label, index, relation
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

// addTextPlanProperty files a "Key: value" line under conditions, output or details, keeping the recorded order.
func addTextPlanProperty(row *planRow, line string) {
	key, value, ok := strings.Cut(line, ": ")
	if !ok || !isTextPlanKey(key) {
		row.details = joinPlanText(row.details, line)
		return
	}
	switch {
	case isConditionKey(key):
		row.conditions = joinPlanText(row.conditions, line)
	case key == "Output":
		row.output = joinPlanText(row.output, value)
	default:
		row.details = joinPlanText(row.details, line)
	}
}

// isTextPlanKey matches property names such as "Index Cond", "Sort Key" and "Heap Fetches".
func isTextPlanKey(key string) bool {
	for _, c := range key {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == ' ' || c == '-') {
			return false
		}
	}
	return key != ""
}

func joinPlanText(have, add string) string {
	if have == "" {
		return add
	}
	return have + "; " + add
}

// textPlanRootLabel returns the label of a plan's first line, without its estimates, for selector labels.
func textPlanRootLabel(line string) string {
	label, _ := cutTextPlanSuffix(strings.TrimSpace(line))
	return label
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
