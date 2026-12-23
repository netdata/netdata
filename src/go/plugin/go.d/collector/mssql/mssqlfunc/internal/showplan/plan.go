// SPDX-License-Identifier: GPL-3.0-or-later

// Package showplan reads the estimated execution plans that SQL Server keeps in Query Store as Showplan XML.
package showplan

import (
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// Plan is the estimated plan of one statement.
type Plan struct {
	Operators      []Operator // depth first; the first one stands for the statement
	MissingIndexes []MissingIndex
	Parameters     []Parameter
	Cursor         bool // has one tree to open the cursor and one to fetch from it
}

// Operator is one step of a plan. SQL Server estimates its numbers when it compiles the plan.
type Operator struct {
	ID         int // position in the plan, starting with 1
	Parent     int // 0 for the statement
	Depth      int
	Name       string
	Object     string // tables, views or functions it reads or changes
	Index      string
	Rows       float64 // of all executions together
	Executions float64
	Cost       float64 // of the operator and everything below it
	SelfCost   float64
	Conditions []string
	Warnings   []string
	Details    []string
	Estimated  bool // false for the statement and the parts of a cursor, which only group operators
}

// MissingIndex is an index that SQL Server suggests for the query.
type MissingIndex struct {
	Table       string
	Keys        []string
	Include     []string
	Improvement float64 // estimated share of the query cost, in percent
}

func (m MissingIndex) String() string {
	text := fmt.Sprintf("%s (%s)", m.Table, strings.Join(m.Keys, ", "))
	if len(m.Include) > 0 {
		text += fmt.Sprintf(" INCLUDE (%s)", strings.Join(m.Include, ", "))
	}
	return text
}

// Parameter is a parameter of the query and the value SQL Server first compiled the plan for.
type Parameter struct {
	Name  string
	Value string // empty when it is not known or must not be shown
}

// Options say how to show a plan.
type Options struct {
	Database string // objects of other databases show their database
	Literals Literals
}

var (
	errNoStatement = errors.New("the plan has no statement")
	errNotXML      = errors.New("the plan is not valid XML")
)

// Parse reads the plan of a statement.
func Parse(text string, options Options) (*Plan, error) {
	root, err := parseElements(text)
	if err != nil {
		return nil, err
	}
	statements := root.find("Statements")
	if statements == nil || len(statements.children) == 0 {
		return nil, errNoStatement
	}
	r := planReader{
		options:  options,
		unquoted: unquotedOf(root.appendConstants(nil)),
	}
	r.statement(statements.children[0])
	r.setSelfCosts()
	return &r.plan, nil
}

type planReader struct {
	options  Options
	unquoted unquotedValues // of the whole plan
	plan     Plan
}

func (r *planReader) statement(e *element) {
	name := cmp.Or(e.attr("StatementType"), "Statement")
	if e.name == "StmtCond" {
		name = "IF or WHILE"
	}
	r.add(Operator{
		Name:    name,
		Details: statementDetails(e),
	})
	cursor := e.child("CursorPlan")
	if cursor == nil {
		// The plan of IF EXISTS (...) and WHILE EXISTS (...) is in their Condition element.
		if queryPlan := e.find("QueryPlan"); queryPlan != nil {
			r.queryPlan(queryPlan, 1)
		}
		return
	}
	r.plan.Cursor = true
	for _, operation := range cursor.named("Operation") {
		name := operation.attr("OperationType")
		switch name {
		case "PopulateQuery":
			name = "Open the cursor"
		case "FetchQuery":
			name = "Fetch from the cursor"
		}
		id := r.add(Operator{
			Parent: 1,
			Depth:  1,
			Name:   name,
		})
		if queryPlan := operation.child("QueryPlan"); queryPlan != nil {
			r.queryPlan(queryPlan, id)
		}
	}
}

func statementDetails(e *element) []string {
	var details []string
	if model := e.attr("CardinalityEstimationModelVersion"); model != "" {
		details = append(details, "Cardinality estimation model: "+model)
	}
	if reason := e.attr("StatementOptmEarlyAbortReason"); reason != "" && reason != "GoodEnoughPlanFound" {
		details = append(details, "Optimization stopped early: "+reason)
	}
	return details
}

// add appends an operator and returns its ID.
func (r *planReader) add(operator Operator) int {
	operator.ID = len(r.plan.Operators) + 1
	r.plan.Operators = append(r.plan.Operators, operator)
	return operator.ID
}

// queryPlan reads the tree below the operator parent and what SQL Server says about the whole tree.
func (r *planReader) queryPlan(e *element, parent int) {
	owner := &r.plan.Operators[parent-1]
	if groups := e.child("MissingIndexes"); groups != nil {
		for _, group := range groups.named("MissingIndexGroup") {
			for _, missing := range group.named("MissingIndex") {
				index := r.missingIndex(missing, group.number("Impact"))
				r.plan.MissingIndexes = append(r.plan.MissingIndexes, index)
				owner.Warnings = append(
					owner.Warnings,
					fmt.Sprintf("Missing index, estimated improvement %.0f%%: %s", index.Improvement, index),
				)
			}
		}
	}
	owner.Warnings = append(owner.Warnings, r.warnings(e.child("Warnings"))...)
	if reason := e.attr("NonParallelPlanReason"); reason != "" {
		owner.Details = append(owner.Details, "Not parallel: "+reason)
	}
	if parameters := e.child("ParameterList"); parameters != nil {
		for _, column := range parameters.named("ColumnReference") {
			parameter := Parameter{
				Name: column.attr("Column"),
			}
			if value := column.attr("ParameterCompiledValue"); r.options.Literals.all {
				parameter.Value = readableExpression(value, []string{value}, r.options.Literals)
			}
			r.plan.Parameters = append(r.plan.Parameters, parameter)
		}
	}
	depth := owner.Depth + 1 // owner is not valid after the first new operator
	for _, operator := range e.named("RelOp") {
		r.operator(operator, parent, depth)
	}
}

func (r *planReader) missingIndex(e *element, improvement float64) MissingIndex {
	index := MissingIndex{
		Table:       r.objectName(e),
		Improvement: improvement,
	}
	// The columns with equality conditions come first, also in the index to create.
	for _, group := range e.named("ColumnGroup") {
		columns := &index.Keys
		if group.attr("Usage") == "INCLUDE" {
			columns = &index.Include
		}
		for _, column := range group.named("Column") {
			*columns = append(*columns, plainName(column.attr("Name")))
		}
	}
	return index
}

// operator reads a RelOp element and the operators below it.
func (r *planReader) operator(e *element, parent, depth int) {
	// The estimates of an operator are for one execution. The inner side of a loop runs again for each outer row.
	executions := 1 + e.number("EstimateRebinds") + e.number("EstimateRewinds")
	operator := Operator{
		Parent:     parent,
		Depth:      depth,
		Name:       e.attr("PhysicalOp"),
		Rows:       e.number("EstimateRows") * executions,
		Executions: executions,
		Cost:       e.number("EstimatedTotalSubtreeCost"),
		Warnings:   r.warnings(e.child("Warnings")),
		Estimated:  true,
	}
	if logical := e.attr("LogicalOp"); logical != "" && logical != operator.Name {
		operator.Name += " (" + logical + ")"
	}

	var below []*element
	for _, part := range e.children {
		switch part.name {
		case "OutputList",
			"Warnings",
			"MemoryFractions",
			"RunTimeInformation",
			"RunTimePartitionSummary",
			"InternalInfo":
			continue
		}
		r.describe(&operator, part)
		below = part.appendOperators(below)
	}
	operator.Details = append(operator.Details, r.commonDetails(e)...)

	id := r.add(operator)
	for _, child := range below {
		r.operator(child, id, depth+1)
	}
}

// commonDetails returns the properties that every operator can have.
func (r *planReader) commonDetails(e *element) []string {
	var details []string
	if e.flag("Parallel") {
		details = append(details, "Parallel")
	}
	if e.attr("EstimatedExecutionMode") == "Batch" {
		details = append(details, "Batch mode")
	}
	if e.attr("EstimatedRowsRead") != "" {
		details = append(details, "Estimated rows read per execution: "+formatNumber(e.number("EstimatedRowsRead")))
	}
	details = append(
		details,
		"Average row size: "+formatNumber(e.number("AvgRowSize"))+" bytes",
		"Estimated I/O cost: "+formatNumber(e.number("EstimateIO")),
		"Estimated CPU cost: "+formatNumber(e.number("EstimateCPU")),
	)
	if columns := r.columns(e.child("OutputList")); len(columns) > 0 {
		details = append(details, "Output: "+strings.Join(columns, ", "))
	}
	return details
}

func formatNumber(value float64) string {
	return strconv.FormatFloat(value, 'f', -1, 64)
}

// describe adds what the element of the physical operator says: objects, conditions and properties.
func (r *planReader) describe(operator *Operator, e *element) {
	switch {
	case e.attr("Storage") == "ColumnStore":
		operator.Name = "Columnstore Index Scan"
	case e.flag("Lookup") && e.name == "IndexScan" && strings.HasPrefix(operator.Name, "Clustered"):
		operator.Name = "Key Lookup"
	}

	var objects, indexes []string
	for _, object := range e.named("Object") {
		objects = appendNew(objects, r.objectName(object))
		indexes = appendNew(indexes, plainName(object.attr("Index")))
	}
	operator.Object, operator.Index = strings.Join(objects, ", "), strings.Join(indexes, ", ")

	condition := func(label, text string) {
		if text != "" {
			operator.Conditions = append(operator.Conditions, label+": "+text)
		}
	}
	detail := func(label, text string) {
		if text != "" {
			operator.Details = append(operator.Details, label+": "+text)
		}
	}
	condition("Seek", r.seek(e))
	condition("Hash keys", r.columnPairs(e.child("HashKeysBuild"), e.child("HashKeysProbe")))
	outer, inner := e.child("OuterSideJoinColumns"), e.child("InnerSideJoinColumns")
	condition("Join", r.columnPairs(outer, inner))
	for _, part := range e.children {
		switch part.name {
		case "Predicate":
			label := "Filter"
			switch {
			case e.name == "NestedLoops":
				label = "Join"
			case e.flag("StartupExpression"):
				label = "Run only if"
			}
			condition(label, r.expression(part))
		case "Residual", "ProbeResidual", "BuildResidual":
			if text := r.expression(part); text != r.columnPairs(inner, outer) { // often repeats the join
				condition("Remaining condition", text)
			}
		case "PassThru":
			condition("Skip if", r.expression(part))
		case "OrderBy":
			detail("Order by", strings.Join(r.orderBy(part), ", "))
		case "GroupBy":
			detail("Group by", strings.Join(r.columns(part), ", "))
		case "PartitionColumns":
			detail("Partition by", strings.Join(r.columns(part), ", "))
		case "OuterReferences":
			detail("For each", strings.Join(r.columns(part), ", "))
		case "TopExpression":
			detail("Top", r.expression(part))
		case "DefinedValues":
			detail("Computes", strings.Join(r.definedValues(part), ", "))
		}
	}
	detail("Partitioning", e.attr("PartitioningType"))
	detail("Scan direction", strings.ToLower(e.attr("ScanDirection")))
}

func appendNew(list []string, text string) []string {
	if text == "" || slices.Contains(list, text) {
		return list
	}
	return append(list, text)
}

// objectName returns schema.table, with the database when it is another one.
func (r *planReader) objectName(e *element) string {
	table := e.attr("Table")
	if table == "" || strings.HasPrefix(table, "[#") {
		return plainName(table) // The work tables of a cursor have no name.
	}
	var parts []string
	database := strings.TrimSuffix(strings.TrimPrefix(e.attr("Database"), "["), "]")
	if database != "" && database != strings.ReplaceAll(r.options.Database, "]", "]]") {
		parts = append(parts, plainName(e.attr("Database")))
	}
	if schema := e.attr("Schema"); schema != "" {
		parts = append(parts, plainName(schema))
	}
	return strings.Join(append(parts, plainName(table)), ".")
}

// expression returns the first expression below e.
func (r *planReader) expression(e *element) string {
	if operator := e.child("ScalarOperator"); operator != nil {
		return r.scalar(operator)
	}
	return ""
}

// scalar returns the text of a ScalarOperator element.
func (r *planReader) scalar(e *element) string {
	return readableExpression(e.attr("ScalarString"), e.appendConstants(nil), r.options.Literals)
}

func (r *planReader) definedValues(e *element) []string {
	var values []string
	for _, value := range e.named("DefinedValue") {
		expression := r.expression(value)
		columns := r.columns(value)
		// A scan defines the columns it reads, which have no expression.
		if expression != "" && len(columns) > 0 {
			values = append(values, columns[0]+" = "+expression)
		}
	}
	return values
}

func (r *planReader) orderBy(e *element) []string {
	var columns []string
	for _, column := range e.named("OrderByColumn") {
		for _, name := range r.columns(column) {
			if !column.flag("Ascending") {
				name += " DESC"
			}
			columns = append(columns, name)
		}
	}
	return columns
}

// columns returns the names of the columns that e lists directly.
func (r *planReader) columns(e *element) []string {
	if e == nil {
		return nil
	}
	var names []string
	for _, column := range e.named("ColumnReference") {
		name := column.attr("Column")
		if !strings.HasPrefix(name, "@") {
			name = plainName("[" + strings.ReplaceAll(name, "]", "]]") + "]")
		}
		if owner := cmp.Or(column.attr("Alias"), column.attr("Table")); owner != "" {
			name = plainName(owner) + "." + name
		}
		names = append(names, name)
	}
	return names
}

func (r *planReader) columnPairs(left, right *element) string {
	leftColumns, rightColumns := r.columns(left), r.columns(right)
	if len(rightColumns) != len(leftColumns) {
		return strings.Join(append(leftColumns, rightColumns...), ", ") // an aggregate has build keys only
	}
	pairs := make([]string, len(leftColumns))
	for i := range pairs {
		pairs[i] = leftColumns[i] + " = " + rightColumns[i]
	}
	return strings.Join(pairs, " AND ")
}

var scanTypes = map[string]string{
	"EQ":            "=",
	"GE":            ">=",
	"GT":            ">",
	"LE":            "<=",
	"LT":            "<",
	"NE":            "<>",
	"IS":            "IS",
	"IS NOT":        "IS NOT",
	"BINARY IS":     "IS",
	"BOTH NULL":     "IS",
	"IS NULL":       "IS NULL",
	"IS NOT NULL":   "IS NOT NULL",
	"ONE NULL":      "IS NOT",
	"BINARY IS NOT": "IS NOT",
}

// seek returns the conditions that an index seek uses. The keys of one seek all apply, and each further seek adds rows.
func (r *planReader) seek(e *element) string {
	var seekKeys []*element
	for _, part := range e.children {
		if part.name == "SeekPredicates" || part.name == "SeekPredicateNew" { // an index spool has the second one
			seekKeys = part.appendNamed(seekKeys, "SeekKeys")
		}
	}
	var seeks []string
	for _, keys := range seekKeys {
		var conditions []string
		for _, key := range keys.children { // Prefix, StartRange, EndRange or IsNotNull
			if key.name == "IsNotNull" {
				for _, column := range r.columns(key) {
					conditions = append(conditions, column+" IS NOT NULL")
				}
				continue
			}
			columns := r.columns(key.child("RangeColumns"))
			var values []*element
			if expressions := key.child("RangeExpressions"); expressions != nil {
				values = expressions.named("ScalarOperator")
			}
			for i, column := range columns {
				value := ""
				if i < len(values) {
					value = " " + r.scalar(values[i])
				}
				scan := key.attr("ScanType")
				conditions = append(conditions, column+" "+cmp.Or(scanTypes[scan], scan)+value)
			}
		}
		if len(conditions) > 0 {
			seeks = append(seeks, strings.Join(conditions, " AND "))
		}
	}
	return strings.Join(seeks, " OR ")
}

func (r *planReader) warnings(e *element) []string {
	if e == nil {
		return nil
	}
	var warnings []string
	if e.flag("NoJoinPredicate") {
		warnings = append(warnings, "No join condition")
	}
	if e.flag("UnmatchedIndexes") {
		warnings = append(warnings, "A filtered index was not used because of a parameter")
	}
	for _, part := range e.children {
		switch part.name {
		case "ColumnsWithNoStatistics":
			warnings = append(warnings, "No statistics on "+strings.Join(r.columns(part), ", "))
		case "ColumnsWithStaleStatistics":
			warnings = append(warnings, "Old statistics on "+strings.Join(r.columns(part), ", "))
		case "PlanAffectingConvert":
			effect := "can skew row estimates"
			if part.attr("ConvertIssue") == "Seek Plan" {
				effect = "can prevent an index seek"
			}
			warning := "Type conversion " + effect
			if conversion := r.conversion(part.attr("Expression")); conversion != "" {
				warning += ": " + conversion
			}
			warnings = appendNew(warnings, warning)
		}
	}
	return warnings
}

// conversion returns only the conversion of an expression that has one, such as CONVERT_IMPLICIT(int,t.code,0) of
// CONVERT_IMPLICIT(int,[t].[code],0)=(5). A warning has no list of the constants in its expression, so the conversion is
// left out when it has a value of the plan that looks like a name.
func (r *planReader) conversion(expression string) string {
	conversion := firstConversion(expression)
	for value := range r.unquoted {
		if strings.Contains(conversion, value) {
			return ""
		}
	}
	if text := readableExpression(conversion, nil, r.options.Literals); text != hiddenValue {
		return text
	}
	return ""
}

// setSelfCosts subtracts the cost of the operators below from the cost of each operator.
func (r *planReader) setSelfCosts() {
	operators := r.plan.Operators
	for i := range operators {
		operators[i].SelfCost = operators[i].Cost
	}
	for _, operator := range operators {
		if operator.Estimated {
			operators[operator.Parent-1].SelfCost -= operator.Cost
		}
	}
	for i := range operators {
		operators[i].SelfCost = max(0, operators[i].SelfCost)
	}
}

// TotalCost is the estimated cost of the statement.
func (p *Plan) TotalCost() float64 {
	total := 0.0
	for _, operator := range p.Operators {
		if operator.Estimated && !p.Operators[operator.Parent-1].Estimated {
			total += operator.Cost
		}
	}
	return total
}

// MostExpensive returns the limit operators with the highest cost of their own, together with everything above them, in
// the order of the plan. It also returns how many operators are left out.
func (p *Plan) MostExpensive(limit int) ([]Operator, int) {
	if len(p.Operators) <= limit {
		return p.Operators, 0
	}
	byCost := make([]int, len(p.Operators))
	for i := range byCost {
		byCost[i] = i
	}
	slices.SortStableFunc(byCost, func(a, b int) int {
		return cmp.Compare(p.Operators[b].SelfCost, p.Operators[a].SelfCost)
	})
	keep := make([]bool, len(p.Operators))
	for _, i := range byCost[:limit] {
		for ; i >= 0 && !keep[i]; i = p.Operators[i].Parent - 1 {
			keep[i] = true
		}
	}
	kept := make([]Operator, 0, limit)
	for i, operator := range p.Operators {
		if keep[i] {
			kept = append(kept, operator)
		}
	}
	return kept, len(p.Operators) - len(kept)
}

// maxLineLength cuts the line of an operator with a very long condition, such as a list of thousands of values.
const maxLineLength = 4096

// Text returns the plan as indented lines without estimates, so that two plans can be compared line by line.
func (p *Plan) Text(limit int) string {
	var text strings.Builder
	for i, operator := range p.Operators {
		if i == limit {
			fmt.Fprintf(&text, "... and %d more operators\n", len(p.Operators)-limit)
			break
		}
		line := strings.Repeat("  ", operator.Depth) + operator.Name
		if operator.Object != "" {
			line += " on " + operator.Object
		}
		if operator.Index != "" {
			line += " (" + operator.Index + ")"
		}
		if len(operator.Conditions) > 0 {
			line += " | " + strings.Join(operator.Conditions, " | ")
		}
		text.WriteString(strmutil.TruncateText(line, maxLineLength) + "\n")
	}
	return strings.TrimSuffix(text.String(), "\n")
}

// element is an XML element without its text, which plans do not use.
type element struct {
	name     string
	attrs    []xml.Attr
	children []*element
}

func parseElements(text string) (*element, error) {
	decoder := xml.NewDecoder(strings.NewReader(text))
	root := &element{}
	open := []*element{root}
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return root, nil
		}
		if err != nil {
			return nil, errNotXML // The error of the decoder can quote a value.
		}
		switch token := token.(type) {
		case xml.StartElement:
			e := &element{
				name:  token.Name.Local,
				attrs: token.Attr,
			}
			parent := open[len(open)-1]
			parent.children = append(parent.children, e)
			open = append(open, e)
		case xml.EndElement:
			open = open[:len(open)-1]
		}
	}
}

func (e *element) attr(name string) string {
	for _, attr := range e.attrs {
		if attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}

func (e *element) flag(name string) bool {
	value := e.attr(name)
	return value == "1" || value == "true"
}

func (e *element) number(name string) float64 {
	value, _ := strconv.ParseFloat(e.attr(name), 64)
	return value
}

func (e *element) child(name string) *element {
	for _, child := range e.children {
		if child.name == name {
			return child
		}
	}
	return nil
}

func (e *element) named(name string) []*element {
	var children []*element
	for _, child := range e.children {
		if child.name == name {
			children = append(children, child)
		}
	}
	return children
}

// find returns the first element of that name in the order of the document.
func (e *element) find(name string) *element {
	for _, child := range e.children {
		if child.name == name {
			return child
		}
		if found := child.find(name); found != nil {
			return found
		}
	}
	return nil
}

// appendNamed adds the elements of that name at any depth.
func (e *element) appendNamed(list []*element, name string) []*element {
	for _, child := range e.children {
		if child.name == name {
			list = append(list, child)
		} else {
			list = child.appendNamed(list, name)
		}
	}
	return list
}

// appendConstants adds the values below e.
func (e *element) appendConstants(list []string) []string {
	for _, child := range e.children {
		if child.name == "Const" {
			list = append(list, child.attr("ConstValue"))
		} else {
			list = child.appendConstants(list)
		}
	}
	return list
}

// appendOperators adds the operators right below e, also those inside expressions.
func (e *element) appendOperators(list []*element) []*element {
	return e.appendNamed(list, "RelOp")
}
