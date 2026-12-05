// SPDX-License-Identifier: GPL-3.0-or-later

package explain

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
// condition expressions in a form the values of the statement do not change (normalizePlanExpr). Costs, estimates,
// output lists, aliases and other details do not count, so the plans one statement gets for different values share a
// fingerprint: custom plans, which hold the values as constants, and the generic plan, which holds parameters.
//
// Values still change the fingerprint when the planner uses them to change the plan: a partitioned table pruned to the
// one partition the values select (or to none) has no Append, and a condition the values simplify (a boolean column
// compared with true is the column alone) reads otherwise. Pruned to several partitions, the plan reads them as a
// set, and its fingerprint stays while they are scanned alike.
//
// The children of an Append or Merge Append are partitions or union members. They count without their relation and
// index names, as a set. Scan bindings are local to each member, so adding an alike partition leaves
// the fingerprint unchanged while changing which input a join condition uses can distinguish two plans.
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

// Fingerprint returns the fingerprint of plan rows, from Plan.Rows or ParseText.
func Fingerprint(rows []Row) string {
	if len(rows) == 0 {
		return ""
	}
	shape, _ := planShape(rows, &scanBindings{prefix: "@r"}, nil)
	sum := sha256.Sum256(shape)
	return hex.EncodeToString(sum[:])[:fingerprintHexLength]
}

// planShape encodes a plan in its enclosing scan scope. When printed node sizes are supplied,
// it also totals the bytes charged to this subtree, counting alike Append members once at every level.
func planShape(rows []Row, root *scanBindings, nodeSizes []int) (json.RawMessage, int) {
	children := make(map[int][]int, len(rows))
	scopes := make([]*scanBindings, len(rows)+1)
	scopes[0] = root
	for i, row := range rows {
		children[row.Parent] = append(children[row.Parent], i)
		scope := scopes[row.Parent]
		if row.Parent != 0 && isAppendNode(rows[row.Parent-1].identity.name) {
			scope = scope.member()
		}
		scope.bind(row.identity.alias)
		scopes[row.ID] = scope
	}
	var encode func(i int) (json.RawMessage, int)
	encode = func(i int) (json.RawMessage, int) {
		row := rows[i]
		node := fingerprintNode{
			Name:         row.identity.name,
			Relationship: normalizePlanExpr(row.Relationship, nil),
		}
		scope := scopes[row.ID]
		node.Conditions = normalizeConditions(row.Conditions, scope.normalizeTerm)
		if scope.outer == nil {
			node.Object, node.Index = row.identity.object, row.identity.index
		} else if row.identity.baseName() == "Function Scan" {
			// JSON identifies the function independently of aliases and physical partitions.
			node.Object = row.identity.object
		}
		isAppend := isAppendNode(row.identity.name)
		var size int
		var charged pgsmMemberSet
		if nodeSizes != nil {
			size = nodeSizes[i]
			if isAppend {
				charged = make(pgsmMemberSet)
			}
		}
		for _, c := range children[row.ID] {
			child, childSize := encode(c)
			node.Children = append(node.Children, child)
			size += charged.charge(child, childSize)
		}
		if isAppend {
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
		return data, size
	}
	return encode(0)
}

// Each Append member numbers its own scans and can reference scans in enclosing scopes.
// An input missing from the covered plan can be compared only within one predicate.
type scanBindings struct {
	outer  *scanBindings
	prefix string
	names  map[string]string
}

func (bindings *scanBindings) member() *scanBindings {
	return &scanBindings{outer: bindings, prefix: bindings.prefix + "m"}
}

func (bindings *scanBindings) bind(alias string) {
	if alias == "" || bindings.names[alias] != "" {
		return
	}
	if bindings.names == nil {
		bindings.names = make(map[string]string)
	}
	bindings.names[alias] = fmt.Sprintf("%s%d", bindings.prefix, len(bindings.names)+1)
}

func (bindings *scanBindings) normalizeTerm(s string) string {
	var unknown map[string]string
	resolve := func(name string) string {
		for scope := bindings; scope != nil; scope = scope.outer {
			if binding := scope.names[name]; binding != "" {
				return binding
			}
		}
		if unknown == nil {
			unknown = make(map[string]string)
		}
		if unknown[name] == "" {
			unknown[name] = fmt.Sprintf("@u%d", len(unknown)+1)
		}
		return unknown[name]
	}
	return collapseConstants(replaceConstants(s, resolve))
}

// isAppendNode reports whether a node name, as fingerprintLabel reads it, is an Append or Merge Append: a node whose
// children are partitions or union members.
func isAppendNode(name string) bool {
	base := strings.TrimPrefix(strings.TrimPrefix(name, "Parallel "), "Async ")
	return base == "Append" || base == "Merge Append"
}
