// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

import (
	"errors"
	"fmt"
	"maps"
	"slices"
)

// ValidateParamDependencies checks the DependsOn declarations of a Function's selectors: each entry names another
// selector of params or the framework's job selector (JobParamID, accepted even where the framework adds none), and
// no selector depends on itself, directly or through others.
func ValidateParamDependencies(params []ParamConfig) error {
	index := make(map[string]int, len(params))
	for i, param := range params {
		index[param.ID] = i
	}
	for _, param := range params {
		for _, id := range param.DependsOn {
			if id == param.ID {
				return fmt.Errorf("parameter %q depends on itself", param.ID)
			}
			if _, ok := index[id]; !ok && id != JobParamID {
				return fmt.Errorf("parameter %q depends on unknown parameter %q", param.ID, id)
			}
		}
	}

	const (
		unvisited = iota
		visiting
		visited
	)
	state := make([]int, len(params))
	var visit func(int) error
	visit = func(i int) error {
		switch state[i] {
		case visiting:
			return fmt.Errorf("parameter %q is part of a dependency cycle", params[i].ID)
		case visited:
			return nil
		}
		state[i] = visiting
		for _, id := range params[i].DependsOn {
			if j, ok := index[id]; ok {
				if err := visit(j); err != nil {
					return err
				}
			}
		}
		state[i] = visited
		return nil
	}
	for i := range params {
		if err := visit(i); err != nil {
			return err
		}
	}
	return nil
}

// RowLink offers, on every row of a table data response, an action that opens another Function of the same node
// with selections taken from the row or from the current request.
type RowLink struct {
	// Name labels the action.
	Name string `json:"name"`
	// Help is an optional tooltip.
	Help string `json:"help,omitempty"`
	// Function is the target's public Function name.
	Function string `json:"function"`
	// Selections set the target's selectors; the target applies its defaults to the others.
	Selections []RowLinkSelection `json:"selections"`
}

// RowLinkSelection sets one target selector from exactly one source.
type RowLinkSelection struct {
	// Param is the target selector ID.
	Param string `json:"param"`
	// Column takes the row's value of this response column.
	Column string `json:"column,omitempty"`
	// Selection takes the current value of this request's selector, such as JobParamID.
	Selection string `json:"selection,omitempty"`
}

// ValidateRowLinks checks row links against the columns and the final selectors of the response that carries them.
// A Selection may name JobParamID even where the framework adds no job selector: the link then leaves it out.
func ValidateRowLinks(links []RowLink, columns map[string]any, params []ParamConfig) error {
	for _, link := range links {
		if err := link.validate(columns, params); err != nil {
			return fmt.Errorf("row link %q: %w", link.Name, err)
		}
	}
	return nil
}

func (l RowLink) validate(columns map[string]any, params []ParamConfig) error {
	if l.Name == "" {
		return errors.New("requires a name")
	}
	if l.Function == "" {
		return errors.New("requires a function")
	}
	if len(l.Selections) == 0 {
		return errors.New("requires at least one selection")
	}
	seen := make(map[string]struct{}, len(l.Selections))
	for _, selection := range l.Selections {
		if selection.Param == "" {
			return errors.New("selection requires a param")
		}
		if _, ok := seen[selection.Param]; ok {
			return fmt.Errorf("sets param %q twice", selection.Param)
		}
		seen[selection.Param] = struct{}{}
		if (selection.Column == "") == (selection.Selection == "") {
			return fmt.Errorf("param %q requires exactly one of column and selection", selection.Param)
		}
		if selection.Column != "" {
			if _, ok := columns[selection.Column]; !ok {
				return fmt.Errorf("param %q reads unknown column %q", selection.Param, selection.Column)
			}
			continue
		}
		if selection.Selection != JobParamID && !hasParam(params, selection.Selection) {
			return fmt.Errorf("param %q reads unknown selector %q", selection.Param, selection.Selection)
		}
	}
	return nil
}

func hasParam(params []ParamConfig, id string) bool {
	for _, param := range params {
		if param.ID == id {
			return true
		}
	}
	return false
}

// ValidateTreeParent checks the tree_parent declaration of a table response's columns: at most one column declares
// it, it names another column of the response, and the response has a unique_key column, whose values the named
// column holds.
func ValidateTreeParent(columns map[string]any) error {
	var tree string // the declaring column; its key may be empty, so hasTree tracks the declaration
	hasTree, hasUniqueKey := false, false
	for _, key := range slices.Sorted(maps.Keys(columns)) {
		column, ok := columns[key].(map[string]any)
		if !ok {
			continue
		}
		if column["unique_key"] == true {
			hasUniqueKey = true
		}
		value, declared := column["tree_parent"]
		if !declared {
			continue
		}
		parent, _ := value.(string)
		switch {
		case parent == "":
			return fmt.Errorf("column %q tree_parent must be a non-empty string", key)
		case hasTree:
			return fmt.Errorf("columns %q and %q both declare tree_parent", tree, key)
		case parent == key:
			return fmt.Errorf("column %q tree_parent names the column itself", key)
		}
		if _, ok := columns[parent]; !ok {
			return fmt.Errorf("column %q tree_parent names unknown column %q", key, parent)
		}
		tree, hasTree = key, true
	}
	if hasTree && !hasUniqueKey {
		return fmt.Errorf("column %q tree_parent requires a unique_key column", tree)
	}
	return nil
}
