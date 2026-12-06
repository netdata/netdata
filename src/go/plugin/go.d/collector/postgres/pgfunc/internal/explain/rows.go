// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

// nodeIdentity identifies the node, its source and index, and its effective column qualifier.
type nodeIdentity struct {
	name   string
	object string // source, quoted as individual SQL identifier components
	index  string // index, quoted as individual SQL identifier components
	alias  string // decoded effective binding (including an implicit source name)
}

func (id nodeIdentity) baseName() string {
	return strings.TrimSuffix(withoutNodeModes(id.name), " Backward")
}

// isAppend reports whether the node is an Append or Merge Append: a node whose children are partitions or union
// members.
func (id nodeIdentity) isAppend() bool {
	base := withoutNodeModes(id.name)
	return base == "Append" || base == "Merge Append"
}

// withoutNodeModes removes the "Parallel " and "Async " prefixes, in the order PostgreSQL prints them, from a node
// name.
func withoutNodeModes(name string) string {
	return strings.TrimPrefix(strings.TrimPrefix(name, "Parallel "), "Async ")
}

// physicalText renders the portion of a PostgreSQL node label that names the physical operator and its inputs.
func (id nodeIdentity) physicalText() string {
	label := id.name
	if id.index != "" {
		if id.baseName() == "Bitmap Index Scan" {
			label += " on " + id.index
		} else {
			label += " using " + id.index
		}
	}
	if id.object != "" {
		label += " on " + id.object
	}
	return label
}

// Row is one plan node as a table row.
type Row struct {
	ID           int
	Parent       int // 0 for the top node
	Depth        int
	Node         string
	NodeType     string
	identity     nodeIdentity
	Relationship string
	Relation     string
	Index        string
	StartupCost  float64
	TotalCost    float64
	PlanRows     json.Number // EXPLAIN estimates can exceed int64
	Width        int64
	Estimated    bool // the node has cost, row and width estimates
	Conditions   string
	Details      string
	Output       string
}

// measuredPrefix starts the details of a text plan node whose line carries EXPLAIN ANALYZE measurements.
const measuredPrefix = "Actual: "

// Measured reports whether the node line of a text plan carries EXPLAIN ANALYZE measurements.
func (r Row) Measured() bool { return strings.HasPrefix(r.Details, measuredPrefix) }

// planRows flattens the plan depth first, in psql order.
func planRows(root *planNode) []Row {
	var rows []Row
	var walk func(n *planNode, parent, depth int)
	walk = func(n *planNode, parent, depth int) {
		conditions, details := nodeProperties(n)
		identity, display := jsonNodeIdentity(n)
		row := Row{
			ID:           len(rows) + 1,
			Parent:       parent,
			Depth:        depth,
			Node:         nodeLine(depth, n.text("Subplan Name"), display),
			NodeType:     n.text("Node Type"),
			identity:     identity,
			Relationship: n.text("Subplan Name"),
			Relation:     qualifiedName(n.text("Schema"), n.text("Relation Name")),
			Index:        n.text("Index Name"),
			StartupCost:  n.number("Startup Cost"),
			TotalCost:    n.number("Total Cost"),
			PlanRows:     n.rowEstimate(),
			Width:        int64(math.Round(n.number("Plan Width"))),
			Estimated:    true,
			Conditions:   strings.Join(conditions, "; "),
			Details:      strings.Join(details, "; "),
			Output:       formatValue(n.fields["Output"]),
		}
		if row.Relationship == "" {
			row.Relationship = n.text("Parent Relationship")
		}
		rows = append(rows, row)
		for _, c := range n.children {
			walk(c, row.ID, depth+1)
		}
	}
	walk(root, 0, 0)

	return rows
}

// nodeLine indents a node label under its parent, as psql does, and starts it with the name of the subplan the node
// heads, such as "CTE recent" or "InitPlan 1", which psql prints on a line of its own.
func nodeLine(depth int, subplan, label string) string {
	if subplan != "" {
		label = subplan + ": " + label
	}
	return strings.Repeat(" ", max(0, 6*(depth-1))) + arrowPrefix(depth) + label
}

// AccessPaths names the tables and indexes the plan reads, in plan order and each once, such as "Index Scan using
// orders_customer_id_idx on orders". A plan that reads no table, such as a bare Result, has none.
func AccessPaths(rows []Row) []string {
	var paths []string
	for _, r := range rows {
		if r.Relation == "" && r.Index == "" {
			continue
		}
		if path := r.identity.physicalText(); !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	return paths
}

func arrowPrefix(depth int) string {
	if depth == 0 {
		return ""
	}
	return childArrow
}

// nodeLabel names a node the way psql prints it, for example "Parallel Index Scan Backward using orders_pkey on
// app.orders o".
func nodeLabel(n *planNode) string {
	_, display := jsonNodeIdentity(n)
	return display
}

func jsonNodeIdentity(n *planNode) (nodeIdentity, string) {
	identity := nodeIdentity{name: nodeName(n)}
	if n.flag("Async Capable") {
		identity.name = "Async " + identity.name
	}
	if n.flag("Parallel Aware") {
		identity.name = "Parallel " + identity.name
	}

	bitmapIndex := n.text("Node Type") == "Bitmap Index Scan"
	if index := n.text("Index Name"); index != "" {
		identity.index = quoteIdent(index)
		if !bitmapIndex && n.text("Scan Direction") == "Backward" {
			identity.name += " Backward"
		}
	}

	var object string
	for _, key := range scanObjectKeys {
		if object = n.text(key); object != "" {
			identity.object = quoteIdent(object)
			if schema := n.text("Schema"); schema != "" {
				identity.object = quoteIdent(schema) + "." + identity.object
			}
			break
		}
	}
	alias, hasAlias := n.fields["Alias"]
	aliasText, _ := alias.(string)
	if !bitmapIndex {
		identity.alias = aliasText
		if !hasAlias {
			identity.alias = object
		}
	}

	display := identity.physicalText()
	if hasAlias && (object == "" || aliasText != object) {
		if object == "" {
			display += " on "
		} else {
			display += " "
		}
		display += quoteIdent(aliasText)
	}
	return identity, display
}

// nodeName is the node type with what psql folds into it: aggregate strategy and mode, join type, set operation,
// foreign operation and custom scan provider.
func nodeName(n *planNode) string {
	nodeType := n.text("Node Type")
	switch nodeType {
	case "Aggregate":
		name := "Aggregate"
		switch n.text("Strategy") {
		case "Sorted":
			name = "GroupAggregate"
		case "Hashed":
			name = "HashAggregate"
		case "Mixed":
			name = "MixedAggregate"
		}
		if mode := n.text("Partial Mode"); mode == "Partial" || mode == "Finalize" {
			name = mode + " " + name
		}
		return name
	case "SetOp":
		name := "SetOp"
		if n.text("Strategy") == "Hashed" {
			name = "HashSetOp"
		}
		if cmd := n.text("Command"); cmd != "" {
			name += " " + cmd
		}
		return name
	case "Foreign Scan":
		if op := n.text("Operation"); op != "" && op != "Select" {
			return "Foreign " + op
		}
	case "Custom Scan":
		if provider := n.text("Custom Plan Provider"); provider != "" {
			return "Custom Scan (" + provider + ")"
		}
	case "Nested Loop", "Merge Join", "Hash Join":
		if jt := n.text("Join Type"); jt != "" && jt != "Inner" {
			return strings.TrimSuffix(nodeType, " Join") + " " + jt + " Join"
		}
	}
	return nodeType
}

// scanObjectKeys name what a scan reads; at most one is present.
var scanObjectKeys = []string{"Relation Name", "Function Name", "CTE Name", "Tuplestore Name", "Table Function Name"}

func qualifiedName(schema, name string) string {
	if schema == "" || name == "" {
		return name
	}
	return schema + "." + name
}

// displayedPlanKeys lists the properties shown by the label or by their own columns.
var displayedPlanKeys = func() map[string]bool {
	keys := map[string]bool{
		"Node Type": true, "Strategy": true, "Partial Mode": true, "Operation": true, "Parent Relationship": true,
		"Subplan Name": true, "Custom Plan Provider": true, "Parallel Aware": true, "Async Capable": true,
		"Startup Cost": true, "Total Cost": true, "Plan Rows": true, "Plan Width": true, "Output": true,
		"Schema": true, "Alias": true, "Index Name": true, "Scan Direction": true, "Join Type": true, "Command": true,
	}
	for _, key := range scanObjectKeys {
		keys[key] = true
	}
	return keys
}()

// isConditionKey matches the expressions that decide which rows a node returns: "Index Cond", "Hash Cond",
// "Filter", "Join Filter", "One-Time Filter", "Run Condition" and similar. EXPLAIN ANALYZE counts such as
// "Rows Removed by Filter" are details.
func isConditionKey(key string) bool {
	if strings.HasPrefix(key, "Rows Removed by ") {
		return false
	}
	return key == "Filter" || key == "Run Condition" || strings.HasSuffix(key, " Cond") ||
		strings.HasSuffix(key, " Filter")
}

// isPropertyKey matches property names such as "Index Cond", "Sort Key" and "Heap Fetches".
func isPropertyKey(key string) bool {
	for _, c := range key {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == ' ' || c == '-') {
			return false
		}
	}
	return key != ""
}

// nodeProperties returns the conditions and details of a node as sorted "Key: value" pairs.
func nodeProperties(n *planNode) (conditions, details []string) {
	for key, value := range n.fields {
		condition := isConditionKey(key)
		if !condition && displayedPlanKeys[key] {
			continue
		}
		formatted := formatValue(value)
		if formatted == "" {
			continue
		}
		pair := key + ": " + formatted
		if condition {
			conditions = append(conditions, pair)
		} else {
			details = append(details, pair)
		}
	}
	slices.Sort(conditions)
	slices.Sort(details)
	return conditions, details
}

func formatValue(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	case bool:
		if v {
			return "true"
		}
		return "false"
	case []any:
		items := make([]string, 0, len(v))
		for _, item := range v {
			items = append(items, formatValue(item))
		}
		return strings.Join(items, ", ")
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}
