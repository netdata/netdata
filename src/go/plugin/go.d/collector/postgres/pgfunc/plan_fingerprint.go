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
// condition expressions with constants and parameters replaced by "?". Costs, estimates, output lists, aliases and
// other details do not count, so the plans one statement gets for different literal values share a fingerprint.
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
		base := strings.TrimPrefix(strings.TrimPrefix(name, "Parallel "), "Async ")
		members := member || base == "Append" || base == "Merge Append"
		for _, c := range children[row.id] {
			node.Children = append(node.Children, encode(c, members))
		}
		if base == "Append" || base == "Merge Append" {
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

// normalizePlanExpr replaces the constants and parameters of a plan expression with "?": quoted strings (a cast after
// one stays), numbers and $n parameters. With unqualified, it also drops the qualifiers of column references, which
// name each partition differently.
func normalizePlanExpr(s string, unqualified bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		c := s[i]
		switch {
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
			b.WriteString(s[i:end])
			i = end
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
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

// completePlanLines drops the last line of a plan text that was cut at a byte limit, which may hold a part of a node
// or a property.
func completePlanLines(text string) string {
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		return text[:i]
	}
	return ""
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
