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
	textPlanHeader = regexp.MustCompile(`^(?:InitPlan|SubPlan) \d+\b|^CTE \S`)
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

// parseTextPlan reads a plan in PostgreSQL's text EXPLAIN format, as pg_stat_monitor and Aurora record it, into the
// rows of the plan table. The Node column keeps each node line as recorded. It never fails: a line it cannot place
// becomes a detail of the closest node, so a cut plan shows what it holds.
func parseTextPlan(text string) []planRow {
	var rows []planRow
	var stack []textPlanFrame
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, " \t\r")
		content := strings.TrimLeft(line, " ")
		if content == "" {
			continue
		}
		col := len(line) - len(content)

		if len(rows) == 0 {
			rows = append(rows, textPlanNode(line, content, 1, 0, 0))
			stack = append(stack, textPlanFrame{
				row:     0,
				propCol: col + 2,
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
	row.nodeType, row.index, row.relation = textPlanTarget(label)
	return row
}

// textPlanTarget splits a node label such as "Index Scan Backward using orders_pkey on app.orders o" into the node
// name, the index and the relation.
func textPlanTarget(label string) (name, index, relation string) {
	name, target, hasTarget := cutUnquoted(label, " on ")
	name, index, hasIndex := cutUnquoted(name, " using ")
	name = strings.TrimSuffix(name, " Backward")
	if hasIndex {
		index = textPlanIdentifier(index)
	}
	if !hasTarget {
		return name, index, ""
	}
	object := textPlanIdentifier(target)
	base := strings.TrimPrefix(strings.TrimPrefix(name, "Parallel "), "Async ")
	switch {
	case base == "Bitmap Index Scan":
		return name, object, ""
	case textPlanModifyNodes[base], strings.HasSuffix(base, "Scan") && !textPlanNonRelationScans[base]:
		return name, index, object
	}
	return name, index, ""
}

// textPlanIdentifier reads a possibly qualified and quoted name at the start of s, without its alias.
func textPlanIdentifier(s string) string {
	var parts []string
	for {
		var part string
		if rest, quoted := strings.CutPrefix(s, `"`); quoted {
			var b strings.Builder
			for {
				i := strings.IndexByte(rest, '"')
				if i < 0 {
					b.WriteString(rest)
					rest = ""
					break
				}
				b.WriteString(rest[:i])
				rest = rest[i+1:]
				if !strings.HasPrefix(rest, `"`) {
					break
				}
				b.WriteByte('"')
				rest = rest[1:]
			}
			part, s = b.String(), rest
		} else {
			end := strings.IndexAny(s, ". ")
			if end < 0 {
				end = len(s)
			}
			part, s = s[:end], s[end:]
		}
		parts = append(parts, part)
		var more bool
		if s, more = strings.CutPrefix(s, "."); !more {
			return strings.Join(parts, ".")
		}
	}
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
