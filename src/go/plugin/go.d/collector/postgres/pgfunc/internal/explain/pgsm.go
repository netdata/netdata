// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"encoding/json"
	"strings"
)

// PgsmPlanTextLimit is the most plan text pg_stat_monitor keeps, in bytes.
const PgsmPlanTextLimit = 1023

// pgsmFingerprintBudget is how much of a pg_stat_monitor plan its fingerprint covers, in bytes of plan text with its
// constants replaced (normalizePlanExpr): its first nodes, while they fit. pg_stat_monitor cuts plan text at
// PgsmPlanTextLimit bytes, so the plans of one statement for longer or shorter constants are cut after other nodes.
// They share the covered nodes while each text holds them and the line of the node after them whole: what the
// constants take beyond the one byte the budget counts for each, the names in Append members, and the members alike
// an earlier one, which the budget does not count, have the rest of the limit less that line.
const pgsmFingerprintBudget = 512

func omitQualifier(string) string { return "" }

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
			if isChildNodeLine(lines[i]) {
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
		for next < len(lines) && !isChildNodeLine(lines[next]) {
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
		identity := textLineIdentity(lines[start])
		if node.counted && isAppendNode(identity.name) {
			node.members = make(pgsmMemberSet)
		}
		open = append(open, node)

		if node.counted {
			// Count the printed layout and the physical object/index, with no charge for a scan alias.
			// In property lines every column qualifier occupies one byte regardless of its spelling.
			prefix := len(lines[start]) - len(strings.TrimPrefix(strings.TrimLeft(lines[start], " "), "->  "))
			size += prefix + len(identity.physicalText()) + 1
			for _, line := range lines[start+1 : next] {
				size += len(normalizePlanExpr(line, func(string) string { return "r" })) + 1
			}
		}
		if size > pgsmFingerprintBudget && start > 0 {
			break // this node does not fit
		}
		if node.counted {
			outer.bind(identity.alias)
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
		if end == 0 || isChildNodeLine(line) {
			sizes = append(sizes, indent+len(textLineIdentity(line).name)+1)
		} else {
			sizes[len(sizes)-1] += len(normalizePlanExpr(line, omitQualifier)) + 1
		}
		end++
	}
	return planShape(parseTextPlanLines(lines[:end]), outer.member(), sizes)
}

// isChildNodeLine reports whether a line of a text plan starts a node below the top one.
func isChildNodeLine(line string) bool {
	return strings.HasPrefix(strings.TrimLeft(line, " "), "->  ")
}
