// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// explainPlan is the output of EXPLAIN (FORMAT JSON, VERBOSE, SETTINGS).
type explainPlan struct {
	root *planNode
	// settings are the planner settings that differ from their built-in defaults, in EXPLAIN order.
	settings []planField
	// queryID is the "Query Identifier" (PostgreSQL 14+ with compute_query_id), or "".
	queryID string
}

// planNode is one plan node. Its properties keep the EXPLAIN order, which is also the psql order.
type planNode struct {
	fields   []planField // properties without "Plans"
	children []*planNode
}

// planField is one property; value is a string, json.Number, bool, []any, map[string]any or nil.
type planField struct {
	key   string
	value any
}

// parseExplainJSON reads EXPLAIN (FORMAT JSON) output: an array that holds one object with the plan.
func parseExplainJSON(data []byte) (*explainPlan, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	if err := expectDelim(dec, '['); err != nil {
		return nil, err
	}
	if err := expectDelim(dec, '{'); err != nil {
		return nil, err
	}
	var plan explainPlan
	for dec.More() {
		key, err := readKey(dec)
		if err != nil {
			return nil, err
		}
		switch key {
		case "Plan":
			if plan.root, err = decodePlanNode(dec); err != nil {
				return nil, err
			}
		case "Settings":
			if err := expectDelim(dec, '{'); err != nil {
				return nil, err
			}
			if plan.settings, err = decodeFields(dec); err != nil {
				return nil, err
			}
		case "Query Identifier":
			var id json.Number
			if err := dec.Decode(&id); err != nil {
				return nil, fmt.Errorf("reading the query identifier: %w", err)
			}
			plan.queryID = id.String()
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
		}
	}
	if plan.root == nil {
		return nil, errors.New("the EXPLAIN output has no plan")
	}
	return &plan, nil
}

// decodePlanNode reads one node object and its "Plans" children.
func decodePlanNode(dec *json.Decoder) (*planNode, error) {
	if err := expectDelim(dec, '{'); err != nil {
		return nil, err
	}
	node := &planNode{}
	for dec.More() {
		key, err := readKey(dec)
		if err != nil {
			return nil, err
		}
		if key != "Plans" {
			var value any
			if err := dec.Decode(&value); err != nil {
				return nil, err
			}
			node.fields = append(node.fields, planField{
				key:   key,
				value: value,
			})
			continue
		}
		if err := expectDelim(dec, '['); err != nil {
			return nil, err
		}
		for dec.More() {
			child, err := decodePlanNode(dec)
			if err != nil {
				return nil, err
			}
			node.children = append(node.children, child)
		}
		if err := expectDelim(dec, ']'); err != nil {
			return nil, err
		}
	}
	return node, expectDelim(dec, '}')
}

// decodeFields reads the rest of an object whose opening brace was consumed.
func decodeFields(dec *json.Decoder) ([]planField, error) {
	var fields []planField
	for dec.More() {
		key, err := readKey(dec)
		if err != nil {
			return nil, err
		}
		var value any
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		fields = append(fields, planField{
			key:   key,
			value: value,
		})
	}
	return fields, expectDelim(dec, '}')
}

func expectDelim(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return fmt.Errorf("reading the EXPLAIN output: %w", err)
	}
	if tok != want {
		return fmt.Errorf("unexpected EXPLAIN output: got %v, want %v", tok, want)
	}
	return nil
}

func readKey(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", fmt.Errorf("reading the EXPLAIN output: %w", err)
	}
	key, ok := tok.(string)
	if !ok {
		return "", fmt.Errorf("unexpected EXPLAIN output: got %v, want a key", tok)
	}
	return key, nil
}

func (n *planNode) lookup(key string) (any, bool) {
	for _, f := range n.fields {
		if f.key == key {
			return f.value, true
		}
	}
	return nil, false
}

func (n *planNode) value(key string) any {
	v, _ := n.lookup(key)
	return v
}

func (n *planNode) text(key string) string {
	s, _ := n.value(key).(string)
	return s
}

func (n *planNode) number(key string) float64 {
	num, _ := n.value(key).(json.Number)
	f, _ := num.Float64()
	return f
}

func (n *planNode) flag(key string) bool {
	b, _ := n.value(key).(bool)
	return b
}

// refusalReason checks the decoded plan before any rows or self costs are produced.
func (p *explainPlan) refusalReason(version int) string {
	var modifiesData, locksRows, prunedPartitions bool
	var visit func(*planNode)
	visit = func(n *planNode) {
		switch n.text("Node Type") {
		case "ModifyTable":
			modifiesData = true
		case "LockRows":
			locksRows = true
		case "Append", "Merge Append":
			if version < pgVersion16 && n.number("Subplans Removed") > 0 {
				prunedPartitions = true
			}
		}
		for _, child := range n.children {
			visit(child)
		}
	}
	visit(p.root)

	switch {
	case modifiesData:
		return reasonModifiesData
	case locksRows:
		return reasonLocksRows
	case prunedPartitions:
		return "PostgreSQL omitted partition scans during initialization, so the complete generic plan is unavailable"
	default:
		return ""
	}
}

// planRow is one plan node as a table row.
type planRow struct {
	id           int
	parent       int // 0 for the top node
	depth        int
	node         string
	nodeType     string
	relationship string
	relation     string
	index        string
	startupCost  float64
	totalCost    float64
	selfCost     float64
	selfCostPct  float64
	rows         json.Number // EXPLAIN estimates can exceed int64
	width        int64
	conditions   string
	details      string
	output       string
}

// planRows flattens the plan depth first, in psql order.
//
// Self cost is a node's total cost minus its children's, at least 0. Its percentage is of the sum of self costs,
// which equals the plan's total cost unless a child costs more than its parent (the inner side of a Nested Loop
// costs one scan but runs once per outer row, so the repeated scans count as the Nested Loop's own cost).
func planRows(root *planNode) []planRow {
	var rows []planRow
	var walk func(n *planNode, parent, depth int)
	walk = func(n *planNode, parent, depth int) {
		estimate, ok := n.value("Plan Rows").(json.Number)
		if !ok {
			estimate = "0"
		}
		row := planRow{
			id:           len(rows) + 1,
			parent:       parent,
			depth:        depth,
			node:         strings.Repeat(" ", max(0, 6*(depth-1))) + arrowPrefix(depth) + nodeLabel(n),
			nodeType:     n.text("Node Type"),
			relationship: n.text("Subplan Name"),
			relation:     qualifiedName(n.text("Schema"), n.text("Relation Name")),
			index:        n.text("Index Name"),
			startupCost:  n.number("Startup Cost"),
			totalCost:    n.number("Total Cost"),
			rows:         estimate,
			width:        int64(math.Round(n.number("Plan Width"))),
			conditions:   joinFields(n, isConditionKey),
			details:      joinFields(n, isDetailKey),
			output:       formatValue(n.value("Output")),
		}
		if row.relationship == "" {
			row.relationship = n.text("Parent Relationship")
		}
		childCost := 0.0
		for _, c := range n.children {
			childCost += c.number("Total Cost")
		}
		row.selfCost = roundCost(max(0, row.totalCost-childCost))

		rows = append(rows, row)
		for _, c := range n.children {
			walk(c, row.id, depth+1)
		}
	}
	walk(root, 0, 0)

	var sum float64
	for _, r := range rows {
		sum += r.selfCost
	}
	if sum > 0 {
		for i := range rows {
			rows[i].selfCostPct = roundCost(rows[i].selfCost / sum * 100)
		}
	}
	return rows
}

// roundCost rounds to the two decimals EXPLAIN prints costs with.
func roundCost(v float64) float64 { return math.Round(v*100) / 100 }

func arrowPrefix(depth int) string {
	if depth == 0 {
		return ""
	}
	return "->  "
}

// nodeLabel names a node the way psql prints it, for example "Parallel Index Scan Backward using orders_pkey on
// app.orders o".
func nodeLabel(n *planNode) string {
	var b strings.Builder
	if n.flag("Parallel Aware") {
		b.WriteString("Parallel ")
	}
	if n.flag("Async Capable") {
		b.WriteString("Async ")
	}
	b.WriteString(nodeName(n))

	if index := n.text("Index Name"); index != "" {
		switch {
		case n.text("Node Type") == "Bitmap Index Scan":
			b.WriteString(" on ")
		case n.text("Scan Direction") == "Backward":
			b.WriteString(" Backward using ")
		default:
			b.WriteString(" using ")
		}
		b.WriteString(quoteIdent(index))
	}
	if target := scanTarget(n); target != "" {
		b.WriteString(" on ")
		b.WriteString(target)
	}
	return b.String()
}

// nodeName is the node type with what psql folds into it: aggregate strategy and mode, join type, set operation,
// modify operation, foreign operation and custom scan provider.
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
	case "ModifyTable":
		if op := n.text("Operation"); op != "" {
			return op
		}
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

// scanTarget is what psql prints after "on": the schema-qualified object and its alias when the alias differs.
func scanTarget(n *planNode) string {
	var object string
	for _, k := range scanObjectKeys {
		if object = n.text(k); object != "" {
			break
		}
	}
	alias, hasAlias := n.lookup("Alias")
	aliasText, _ := alias.(string)
	if object == "" && !hasAlias {
		return ""
	}
	var parts []string
	if object != "" {
		name := quoteIdent(object)
		if schema := n.text("Schema"); schema != "" {
			name = quoteIdent(schema) + "." + name
		}
		parts = append(parts, name)
	}
	if hasAlias && (object == "" || aliasText != object) {
		parts = append(parts, quoteIdent(aliasText))
	}
	return strings.Join(parts, " ")
}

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

// labelKeys are properties shown by the label or by their own columns.
var labelKeys = map[string]bool{
	"Node Type": true, "Strategy": true, "Partial Mode": true, "Operation": true, "Parent Relationship": true,
	"Subplan Name": true, "Custom Plan Provider": true, "Parallel Aware": true, "Async Capable": true,
	"Startup Cost": true, "Total Cost": true, "Plan Rows": true, "Plan Width": true, "Output": true,
	"Relation Name": true, "Function Name": true, "CTE Name": true, "Tuplestore Name": true,
	"Table Function Name": true, "Schema": true, "Alias": true, "Index Name": true, "Scan Direction": true,
	"Join Type": true, "Command": true,
}

// isConditionKey matches the expressions that decide which rows a node returns: "Index Cond", "Hash Cond",
// "Filter", "Join Filter", "One-Time Filter", "Run Condition" and similar.
func isConditionKey(key string) bool {
	return key == "Filter" || key == "Run Condition" || strings.HasSuffix(key, " Cond") ||
		strings.HasSuffix(key, " Filter")
}

func isDetailKey(key string) bool {
	return !labelKeys[key] && !isConditionKey(key)
}

// joinFields formats the selected properties as "Key: value" pairs in EXPLAIN order.
func joinFields(n *planNode, keep func(string) bool) string {
	var parts []string
	for _, f := range n.fields {
		if !keep(f.key) {
			continue
		}
		if v := formatValue(f.value); v != "" {
			parts = append(parts, f.key+": "+v)
		}
	}
	return strings.Join(parts, "; ")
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

type planColumn struct {
	funcapi.ColumnMeta
	value func(r *planRow) any
}

// planColumns are the columns of a plan response; rowId keeps the psql order.
var planColumns = []planColumn{
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "rowId",
		Tooltip:   "Row ID",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		UniqueKey: true,
	}, value: func(r *planRow) any { return r.id }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "node",
		Tooltip:   "Node",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Sticky:    true,
		FullWidth: true,
	}, value: func(r *planRow) any { return r.node }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "nodeType",
		Tooltip:   "Node Type",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.nodeType }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "relation",
		Tooltip:   "Relation",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.relation }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "index",
		Tooltip:   "Index",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.index }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "startupCost",
		Tooltip:       "Startup Cost",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       false,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.startupCost }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "totalCost",
		Tooltip:       "Total Cost",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.totalCost }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "selfCost",
		Tooltip:       "Self Cost",
		Type:          funcapi.FieldTypeFloat,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummarySum,
		Filter:        funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.selfCost }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "selfCostPct",
		Tooltip:       "Self Cost %",
		Type:          funcapi.FieldTypeFloat,
		Units:         "%",
		Visualization: funcapi.FieldVisualBar,
		Transform:     funcapi.FieldTransformNumber,
		DecimalPoints: 1,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Visible:       true,
		Summary:       funcapi.FieldSummarySum,
		Filter:        funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.selfCostPct }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "rows",
		Tooltip:   "Rows",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Visible:   true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.rows }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "width",
		Tooltip:   "Width",
		Type:      funcapi.FieldTypeInteger,
		Units:     "bytes",
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.width }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "conditions",
		Tooltip:   "Conditions",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r *planRow) any { return r.conditions }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "details",
		Tooltip:   "Details",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r *planRow) any { return r.details }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "output",
		Tooltip:   "Output",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  false,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		Wrap:      true,
	}, value: func(r *planRow) any { return r.output }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "depth",
		Tooltip:   "Depth",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, value: func(r *planRow) any { return r.depth }},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "parent",
		Tooltip:   "Parent",
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
	}, value: func(r *planRow) any {
		if r.parent == 0 {
			return nil
		}
		return r.parent
	}},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "relationship",
		Tooltip:   "Relationship",
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Visible:   false,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, value: func(r *planRow) any { return r.relationship }},
}

func planColumnSet() funcapi.ColumnSet[planColumn] {
	return funcapi.Columns(planColumns, func(c planColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// planData returns the rows as the response data, one []any per row in planColumns order.
func planData(rows []planRow) [][]any {
	data := make([][]any, 0, len(rows))
	for i := range rows {
		row := make([]any, len(planColumns))
		for j, col := range planColumns {
			row[j] = col.value(&rows[i])
		}
		data = append(data, row)
	}
	return data
}
