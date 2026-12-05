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

// The budget counts the column qualifiers of property lines by two rules that recorded fingerprints depend on: each
// qualifier of a node counted on its own takes one byte whatever its spelling (oneByteQualifier), and the qualifiers
// of an Append member, which counts through its shape, take none (omitQualifier).
func oneByteQualifier(string) string { return "r" }

func omitQualifier(string) string { return "" }

// PgsmFingerprintText returns the part of a pg_stat_monitor plan text its fingerprint covers: whole nodes, the first
// one always, while the text with its constants replaced stays within pgsmFingerprintBudget bytes. A member of an
// Append or Merge Append counts its shape (pgsmMemberShape) with its children, and a member alike an earlier one
// counts nothing, as the fingerprint counts it once: a new partition scanned like the others, or values that select
// other partitions scanned alike, leave the covered nodes alike. A cut text first loses its incomplete tail
// (dropIncompleteTail).
func PgsmFingerprintText(text string, truncated bool) string {
	lines := textPlanLines(text)
	if truncated {
		lines = dropIncompleteTail(lines)
	}

	type openNode struct {
		col     int           // of the node line's arrow
		members pgsmMemberSet // shapes charged to this Append or Merge Append
		counted bool          // its lines count toward the budget
	}
	var open []openNode
	outer := rootScope() // scans already covered outside Append members
	size, end := 0, 0    // end is the line after the last node that fits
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
		if node.counted && identity.isAppend() {
			node.members = make(pgsmMemberSet)
		}
		open = append(open, node)

		if node.counted {
			// Count the printed layout and the physical object/index, with no charge for a scan alias.
			prefix := len(lines[start]) - len(strings.TrimPrefix(strings.TrimLeft(lines[start], " "), childArrow))
			size += prefix + len(identity.physicalText()) + 1
			for _, line := range lines[start+1 : next] {
				size += len(normalizePlanExpr(line, oneByteQualifier)) + 1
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

// dropIncompleteTail drops the lines of a cut text that may be incomplete: the last line, which may hold a part of a
// node or a property, and the last node, which may have lost properties or children, so whether all of it fits the
// budget is unknown. Only the top node, when it is the last, keeps its line.
func dropIncompleteTail(lines []string) []string {
	lines = lines[:len(lines)-1]
	last := 0
	for i := 1; i < len(lines); i++ {
		if isChildNodeLine(lines[i]) {
			last = i
		}
	}
	return lines[:min(max(last, 1), len(lines))]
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

// pgsmMemberShape returns the shape of the Append member that starts the lines, in the structural identity the
// fingerprint uses, so alike members count once, and its size: for each node line its indentation and node name,
// without the arrow, object and index, and its property lines without column qualifiers (omitQualifier).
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
	return strings.HasPrefix(strings.TrimLeft(line, " "), childArrow)
}
