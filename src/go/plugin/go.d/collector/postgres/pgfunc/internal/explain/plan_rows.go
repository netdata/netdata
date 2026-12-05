// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
)

// Plan holds the single plan returned by EXPLAIN (FORMAT JSON, VERBOSE, SETTINGS).
type Plan struct {
	root     *planNode
	settings map[string]any
}

type planNode struct {
	fields   map[string]any
	children []*planNode
}

// ParseJSON decodes the output of EXPLAIN (FORMAT JSON), which must hold exactly one plan.
func ParseJSON(data []byte) (*Plan, error) {
	var plans []struct {
		Plan     map[string]any
		Settings map[string]any
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&plans); err != nil {
		return nil, err
	}
	if len(bytes.Trim(data[dec.InputOffset():], " \t\n\r")) != 0 || len(plans) != 1 || plans[0].Plan == nil {
		return nil, errors.New("expected a single EXPLAIN plan")
	}
	root, err := buildPlanNode(plans[0].Plan)
	if err != nil {
		return nil, err
	}
	return &Plan{root: root, settings: plans[0].Settings}, nil
}

// Rows returns the plan as table rows, depth first in psql order.
func (p *Plan) Rows() []Row { return planRows(p.root) }

// Text returns the plan rendered as PostgreSQL text EXPLAIN output.
func (p *Plan) Text() string { return renderPlanText(p.root) }

// RootLabel returns the label of the top plan node.
func (p *Plan) RootLabel() string { return nodeLabel(p.root) }

// Settings returns the planner settings EXPLAIN reported, with values formatted for display.
func (p *Plan) Settings() map[string]string {
	settings := make(map[string]string, len(p.settings))
	for key, value := range p.settings {
		settings[key] = formatValue(value)
	}
	return settings
}

// Keep unknown node properties for Details and preserve the order of the Plans array.
func buildPlanNode(fields map[string]any) (*planNode, error) {
	node := &planNode{fields: fields}
	raw, hasChildren := fields["Plans"]
	if !hasChildren {
		return node, nil
	}
	children, ok := raw.([]any)
	if !ok {
		return nil, errors.New("expected an array of EXPLAIN child plans")
	}
	delete(fields, "Plans")
	for _, child := range children {
		fields, ok := child.(map[string]any)
		if !ok {
			return nil, errors.New("expected an EXPLAIN child plan object")
		}
		n, err := buildPlanNode(fields)
		if err != nil {
			return nil, err
		}
		node.children = append(node.children, n)
	}
	return node, nil
}

func (n *planNode) text(key string) string {
	s, _ := n.fields[key].(string)
	return s
}

func (n *planNode) number(key string) float64 {
	num, _ := n.fields[key].(json.Number)
	f, _ := num.Float64()
	return f
}

func (n *planNode) flag(key string) bool {
	b, _ := n.fields[key].(bool)
	return b
}

// Inspection holds the plan properties that decide whether the plan may be shown.
type Inspection struct {
	ModifiesData    bool // a ModifyTable node
	LocksRows       bool // a LockRows node
	RemovedSubplans bool // an Append or Merge Append node with "Subplans Removed" > 0
}

// Inspect walks the decoded plan before any rows are produced.
func (p *Plan) Inspect() Inspection {
	var in Inspection
	var visit func(*planNode)
	visit = func(n *planNode) {
		switch n.text("Node Type") {
		case "ModifyTable":
			in.ModifiesData = true
		case "LockRows":
			in.LocksRows = true
		case "Append", "Merge Append":
			if n.number("Subplans Removed") > 0 {
				in.RemovedSubplans = true
			}
		}
		for _, child := range n.children {
			visit(child)
		}
	}
	visit(p.root)
	return in
}

// planLabel identifies the node, its source and index, and its effective column qualifier.
type planLabel struct {
	name   string
	object string // source, quoted as individual SQL identifier components
	index  string // index, quoted as individual SQL identifier components
	alias  string // decoded effective binding (including an implicit source name)
}

func (l planLabel) baseName() string {
	name := strings.TrimPrefix(strings.TrimPrefix(l.name, "Parallel "), "Async ")
	return strings.TrimSuffix(name, " Backward")
}

// physicalText renders the portion of a PostgreSQL node label that names the physical operator and its inputs.
func (l planLabel) physicalText() string {
	label := l.name
	if l.index != "" {
		if l.baseName() == "Bitmap Index Scan" {
			label += " on " + l.index
		} else {
			label += " using " + l.index
		}
	}
	if l.object != "" {
		label += " on " + l.object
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
	label        planLabel
	Relationship string
	Relation     string
	Index        string
	StartupCost  float64
	TotalCost    float64
	Rows         json.Number // EXPLAIN estimates can exceed int64
	Width        int64
	Estimated    bool // the node has cost, row and width estimates
	Conditions   string
	Details      string
	Output       string
}

// planRows flattens the plan depth first, in psql order.
func planRows(root *planNode) []Row {
	var rows []Row
	var walk func(n *planNode, parent, depth int)
	walk = func(n *planNode, parent, depth int) {
		estimate, ok := n.fields["Plan Rows"].(json.Number)
		if !ok {
			estimate = "0"
		}
		conditions, details := planProperties(n)
		label, display := planNodeLabel(n)
		row := Row{
			ID:           len(rows) + 1,
			Parent:       parent,
			Depth:        depth,
			Node:         strings.Repeat(" ", max(0, 6*(depth-1))) + arrowPrefix(depth) + display,
			NodeType:     n.text("Node Type"),
			label:        label,
			Relationship: n.text("Subplan Name"),
			Relation:     qualifiedName(n.text("Schema"), n.text("Relation Name")),
			Index:        n.text("Index Name"),
			StartupCost:  n.number("Startup Cost"),
			TotalCost:    n.number("Total Cost"),
			Rows:         estimate,
			Width:        int64(math.Round(n.number("Plan Width"))),
			Estimated:    true,
			Conditions:   conditions,
			Details:      details,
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

func arrowPrefix(depth int) string {
	if depth == 0 {
		return ""
	}
	return "->  "
}

// nodeLabel names a node the way psql prints it, for example "Parallel Index Scan Backward using orders_pkey on
// app.orders o".
func nodeLabel(n *planNode) string {
	_, display := planNodeLabel(n)
	return display
}

func planNodeLabel(n *planNode) (planLabel, string) {
	label := planLabel{name: nodeName(n)}
	if n.flag("Async Capable") {
		label.name = "Async " + label.name
	}
	if n.flag("Parallel Aware") {
		label.name = "Parallel " + label.name
	}

	bitmapIndex := n.text("Node Type") == "Bitmap Index Scan"
	if index := n.text("Index Name"); index != "" {
		label.index = quoteIdent(index)
		if !bitmapIndex && n.text("Scan Direction") == "Backward" {
			label.name += " Backward"
		}
	}

	var object string
	for _, key := range scanObjectKeys {
		if object = n.text(key); object != "" {
			label.object = quoteIdent(object)
			if schema := n.text("Schema"); schema != "" {
				label.object = quoteIdent(schema) + "." + label.object
			}
			break
		}
	}
	alias, hasAlias := n.fields["Alias"]
	aliasText, _ := alias.(string)
	if !bitmapIndex {
		label.alias = aliasText
		if !hasAlias {
			label.alias = object
		}
	}

	display := label.physicalText()
	if hasAlias && (object == "" || aliasText != object) {
		if object == "" {
			display += " on "
		} else {
			display += " "
		}
		display += quoteIdent(aliasText)
	}
	return label, display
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

// quoteIdent quotes a name that is not a plain lower-case identifier, like quote_identifier() without the keyword
// check.
func quoteIdent(name string) string {
	plain := name != "" && !isDigit(name[0])
	for i := 0; plain && i < len(name); i++ {
		c := name[i]
		plain = c >= 'a' && c <= 'z' || isDigit(c) || c == '_'
	}
	if plain {
		return name
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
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

// planProperties formats conditions and details as sorted "Key: value" pairs.
func planProperties(n *planNode) (string, string) {
	conditions, details := nodeProperties(n)
	return strings.Join(conditions, "; "), strings.Join(details, "; ")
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
