// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParamConfigSelectorRelationsMetadata(t *testing.T) {
	for name, test := range map[string]struct {
		config ParamConfig
		want   map[string]any
	}{
		"undeclared": {
			config: ParamConfig{ID: "plan", Name: "Plan", Options: []ParamOption{{ID: "auto", Name: "Automatic"}}},
			want: map[string]any{
				"id": "plan", "name": "Plan", "type": "select",
				"options": []map[string]any{{"id": "auto", "name": "Automatic", "defaultSelected": true}},
			},
		},
		"declared": {
			config: ParamConfig{
				ID: "plan", Name: "Plan", Options: []ParamOption{{ID: "auto", Name: "Automatic"}},
				DependsOn: []string{"statement"}, UnsetOnNotFound: true, AcceptsUnlisted: true,
			},
			want: map[string]any{
				"id": "plan", "name": "Plan", "type": "select",
				"options":    []map[string]any{{"id": "auto", "name": "Automatic", "defaultSelected": true}},
				"depends_on": []string{"statement"}, "unset_on_not_found": true, "accepts_unlisted": true,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, test.config.RequiredParam())
		})
	}
}

func TestParamConfigDependsOnMetadataOwnsItsValues(t *testing.T) {
	config := ParamConfig{ID: "plan", DependsOn: []string{"statement"}}
	config.RequiredParam()["depends_on"].([]string)[0] = "changed"
	assert.Equal(t, []string{"statement"}, config.DependsOn)
}

func TestValidateParamDependencies(t *testing.T) {
	for name, test := range map[string]struct {
		params  []ParamConfig
		wantErr string
	}{
		"no declarations": {
			params: []ParamConfig{{ID: "a"}, {ID: "b"}},
		},
		"chain": {
			params: []ParamConfig{{ID: "plan", DependsOn: []string{"statement"}}, {ID: "statement"}},
		},
		"job selector declared by the framework later": {
			params: []ParamConfig{{ID: "statement", DependsOn: []string{JobParamID}}},
		},
		"job selector present": {
			params: []ParamConfig{{ID: JobParamID}, {ID: "statement", DependsOn: []string{JobParamID}}},
		},
		"unknown selector": {
			params:  []ParamConfig{{ID: "plan", DependsOn: []string{"statement"}}},
			wantErr: `parameter "plan" depends on unknown parameter "statement"`,
		},
		"self": {
			params:  []ParamConfig{{ID: "plan", DependsOn: []string{"plan"}}},
			wantErr: `parameter "plan" depends on itself`,
		},
		"cycle": {
			params: []ParamConfig{
				{ID: "a", DependsOn: []string{"b"}},
				{ID: "b", DependsOn: []string{"c"}},
				{ID: "c", DependsOn: []string{"a"}},
			},
			wantErr: "dependency cycle",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := ValidateParamDependencies(test.params)
			if test.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestRowLinkWireFormat(t *testing.T) {
	links := []RowLink{{
		Name:     "Query Plan",
		Help:     "Show the plan of this statement",
		Function: "postgres:query-plan",
		Selections: []RowLinkSelection{
			{Param: JobParamID, Selection: JobParamID},
			{Param: "statement", Column: "rowId"},
		},
	}, {
		Name:       "Errors",
		Function:   "mysql:error-info",
		Selections: []RowLinkSelection{{Param: "digest", Column: "digest"}},
	}}

	data, err := json.Marshal(links)
	require.NoError(t, err)
	assert.JSONEq(t, `[
		{"name": "Query Plan", "help": "Show the plan of this statement", "function": "postgres:query-plan",
		 "selections": [{"param": "__job", "selection": "__job"}, {"param": "statement", "column": "rowId"}]},
		{"name": "Errors", "function": "mysql:error-info", "selections": [{"param": "digest", "column": "digest"}]}
	]`, string(data))
}

func TestValidateRowLinks(t *testing.T) {
	columns := map[string]any{"rowId": map[string]any{"index": 0}, "query": map[string]any{"index": 1}}
	params := []ParamConfig{{ID: "__sort"}}
	valid := func() RowLink {
		return RowLink{
			Name:     "Query Plan",
			Function: "postgres:query-plan",
			Selections: []RowLinkSelection{
				{Param: JobParamID, Selection: JobParamID},
				{Param: "statement", Column: "rowId"},
			},
		}
	}
	for name, test := range map[string]struct {
		change  func(*RowLink)
		wantErr string
	}{
		"valid, job selector absent": {
			change: func(*RowLink) {},
		},
		"selection of a response selector": {
			change: func(link *RowLink) { link.Selections[0] = RowLinkSelection{Param: "sort", Selection: "__sort"} },
		},
		"missing name": {
			change:  func(link *RowLink) { link.Name = "" },
			wantErr: "requires a name",
		},
		"missing function": {
			change:  func(link *RowLink) { link.Function = "" },
			wantErr: "requires a function",
		},
		"no selections": {
			change:  func(link *RowLink) { link.Selections = nil },
			wantErr: "requires at least one selection",
		},
		"missing param": {
			change:  func(link *RowLink) { link.Selections[1].Param = "" },
			wantErr: "selection requires a param",
		},
		"duplicate param": {
			change:  func(link *RowLink) { link.Selections[1].Param = JobParamID },
			wantErr: `sets param "__job" twice`,
		},
		"no source": {
			change:  func(link *RowLink) { link.Selections[1].Column = "" },
			wantErr: `param "statement" requires exactly one of column and selection`,
		},
		"two sources": {
			change:  func(link *RowLink) { link.Selections[1].Selection = "__sort" },
			wantErr: `param "statement" requires exactly one of column and selection`,
		},
		"unknown column": {
			change:  func(link *RowLink) { link.Selections[1].Column = "queryId" },
			wantErr: `unknown column "queryId"`,
		},
		"unknown selector": {
			change:  func(link *RowLink) { link.Selections[0].Selection = "database" },
			wantErr: `unknown selector "database"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			link := valid()
			test.change(&link)
			err := ValidateRowLinks([]RowLink{link}, columns, params)
			if test.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestValidateTreeParent(t *testing.T) {
	treeColumns := func() map[string]any {
		return map[string]any{
			"Order":  map[string]any{"index": 0, "unique_key": true},
			"Node":   map[string]any{"index": 1, "unique_key": false, "tree_parent": "Parent"},
			"Parent": map[string]any{"index": 2, "unique_key": false},
		}
	}
	column := func(columns map[string]any, key string) map[string]any { return columns[key].(map[string]any) }
	for name, test := range map[string]struct {
		change  func(columns map[string]any)
		wantErr string
	}{
		"valid": {
			change: func(map[string]any) {},
		},
		"no declaration": {
			change: func(c map[string]any) {
				delete(column(c, "Node"), "tree_parent")
				column(c, "Order")["unique_key"] = false
			},
		},
		"no columns": {
			change: func(c map[string]any) { clear(c) },
		},
		"unknown column": {
			change:  func(c map[string]any) { column(c, "Node")["tree_parent"] = "Parent ID" },
			wantErr: `column "Node" tree_parent names unknown column "Parent ID"`,
		},
		"the column itself": {
			change:  func(c map[string]any) { column(c, "Node")["tree_parent"] = "Node" },
			wantErr: `column "Node" tree_parent names the column itself`,
		},
		"empty": {
			change:  func(c map[string]any) { column(c, "Node")["tree_parent"] = "" },
			wantErr: `column "Node" tree_parent must be a non-empty string`,
		},
		"not a string": {
			change:  func(c map[string]any) { column(c, "Node")["tree_parent"] = 2 },
			wantErr: `column "Node" tree_parent must be a non-empty string`,
		},
		"two declarations": {
			change:  func(c map[string]any) { column(c, "Parent")["tree_parent"] = "Order" },
			wantErr: `columns "Node" and "Parent" both declare tree_parent`,
		},
		"no unique key": {
			change:  func(c map[string]any) { column(c, "Order")["unique_key"] = false },
			wantErr: `column "Node" tree_parent requires a unique_key column`,
		},
		"empty column key and a second declaration": {
			change: func(c map[string]any) {
				c[""] = c["Node"]
				delete(c, "Node")
				column(c, "Parent")["tree_parent"] = "Order"
			},
			wantErr: `columns "" and "Parent" both declare tree_parent`,
		},
		"empty column key without a unique key": {
			change: func(c map[string]any) {
				c[""] = c["Node"]
				delete(c, "Node")
				column(c, "Order")["unique_key"] = false
			},
			wantErr: `column "" tree_parent requires a unique_key column`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			columns := treeColumns()
			test.change(columns)
			err := ValidateTreeParent(columns)
			if test.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.EqualError(t, err, test.wantErr)
		})
	}
}
