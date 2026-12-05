// SPDX-License-Identifier: GPL-3.0-or-later

package explain

import (
	"bytes"
	"encoding/json"
	"errors"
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

// Text returns the plan rendered in the layout of PostgreSQL's text EXPLAIN output, without output lists and with
// conditions and details sorted (renderPlanText).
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

// rowEstimate returns the node's "Plan Rows", or "0" when the plan has none, for the table and the rendered text alike.
func (n *planNode) rowEstimate() json.Number {
	rows, ok := n.fields["Plan Rows"].(json.Number)
	if !ok {
		return "0"
	}
	return rows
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
