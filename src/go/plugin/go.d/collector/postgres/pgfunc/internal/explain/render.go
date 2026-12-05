// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// renderPlanText writes a JSON plan the way psql prints a text plan with costs: each node with its estimates, then
// its conditions and details. Output lists are left out.
func renderPlanText(root *planNode) string {
	var b strings.Builder
	var walk func(n *planNode, arrowCol int)
	walk = func(n *planNode, arrowCol int) {
		propCol := 2
		if arrowCol >= 0 {
			b.WriteString(strings.Repeat(" ", arrowCol))
			b.WriteString(childArrow)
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
