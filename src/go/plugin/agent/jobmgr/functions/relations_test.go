// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func relationsTestParams() []funcapi.ParamConfig {
	return []funcapi.ParamConfig{
		{
			ID:        "statement",
			Name:      "Statement",
			Options:   []funcapi.ParamOption{{ID: "s1", Name: "First"}},
			DependsOn: []string{funcapi.JobParamID},
		},
		{
			ID:        "plan",
			Name:      "Plan",
			Options:   []funcapi.ParamOption{{ID: "auto", Name: "Automatic"}},
			DependsOn: []string{"statement"},
		},
	}
}

// relationsTestRawParams adds the selector flags that only raw request handlers can declare.
func relationsTestRawParams() []funcapi.ParamConfig {
	params := relationsTestParams()
	for i := range params {
		params[i].UnsetOnNotFound = true
		params[i].AcceptsUnlisted = true
	}
	return params
}

func relationsTestMethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return relationsTestParams(), nil
}

func relationsTestLinks() []funcapi.RowLink {
	return []funcapi.RowLink{{
		Name:     "Query Plan",
		Help:     "Show the plan of this statement",
		Function: "module:plan",
		Selections: []funcapi.RowLinkSelection{
			{Param: funcapi.JobParamID, Selection: funcapi.JobParamID},
			{Param: "statement", Column: "rowId"},
		},
	}}
}

func relationsTestResponse() *funcapi.FunctionResponse {
	return &funcapi.FunctionResponse{
		Columns: map[string]any{
			"rowId":    map[string]any{"index": 0, "name": "Row ID", "type": "string"},
			"plan":     map[string]any{"index": 1, "name": "Plan", "type": "string", "compare_with": "previous"},
			"previous": map[string]any{"index": 2, "name": "Previous plan", "type": "string"},
		},
		Data:     [][]any{{"s1", "Seq Scan", "Index Scan"}},
		RowLinks: relationsTestLinks(),
	}
}

func TestFunctionSelectorRelationsAndRowLinks(t *testing.T) {
	wantParams := map[string]map[string]any{
		"statement": {"depends_on": []any{"__job"}},
		"plan":      {"depends_on": []any{"statement"}},
	}
	wantLinks := []any{map[string]any{
		"name": "Query Plan", "help": "Show the plan of this statement", "function": "module:plan",
		"selections": []any{
			map[string]any{"param": "__job", "selection": "__job"},
			map[string]any{"param": "statement", "column": "rowId"},
		},
	}}
	for name, test := range map[string]struct {
		mode    string
		withJob bool
	}{
		"shared jobs":     {mode: "shared", withJob: true},
		"single instance": {mode: "single"},
	} {
		t.Run(name, func(t *testing.T) {
			method := funcapi.FunctionConfig{ID: "events", RequiredParams: relationsTestParams()}
			h := newFunctionInfoHarness(t, method, test.mode, func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &structuredInfoHandler{
					t:      t,
					params: relationsTestMethodParams,
					handle: func(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
						return relationsTestResponse()
					},
				}
			})

			info := h.call(t, []string{"info"}, nil, 200)
			assertFunctionInfoSchema(t, info, "info_response")
			infoParams, infoLinks := decodeRelations(t, info)
			assert.Equal(t, wantParams, infoParams)
			assert.Nil(t, infoLinks, "info responses never carry row links")
			assert.Equal(t, test.withJob, hasRequiredParam(t, info, funcapi.JobParamID))

			data := h.call(t, nil, nil, 200)
			assertFunctionInfoSchema(t, data, "data_response")
			dataParams, dataLinks := decodeRelations(t, data)
			assert.Equal(t, wantParams, dataParams)
			assert.Equal(t, wantLinks, dataLinks)
		})
	}
}

func TestFunctionRawRequestSelectorFlags(t *testing.T) {
	wantParams := map[string]map[string]any{
		"statement": {"depends_on": []any{"__job"}, "unset_on_not_found": true, "accepts_unlisted": true},
		"plan":      {"depends_on": []any{"statement"}, "unset_on_not_found": true, "accepts_unlisted": true},
	}
	method := funcapi.FunctionConfig{
		ID:             "events",
		RawRequest:     true,
		ManagedInfo:    true,
		RequiredParams: relationsTestRawParams(),
	}
	h := newManagedInfoHarness(t, method, "single", func(_ context.Context, _ string, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
		if req.Info {
			return &funcapi.FunctionResponse{}
		}
		return relationsTestResponse()
	})

	info := h.call(t, []string{"info"}, nil, 200)
	assertFunctionInfoSchema(t, info, "info_response")
	infoParams, _ := decodeRelations(t, info)
	assert.Equal(t, wantParams, infoParams)

	data := h.call(t, nil, nil, 200)
	assertFunctionInfoSchema(t, data, "data_response")
	dataParams, dataLinks := decodeRelations(t, data)
	assert.Equal(t, wantParams, dataParams)
	assert.NotNil(t, dataLinks)
}

func TestFunctionRejectsInvalidRelations(t *testing.T) {
	for name, test := range map[string]struct {
		params   func() []funcapi.ParamConfig
		response func() *funcapi.FunctionResponse
		want     string
	}{
		"selector flags from MethodParams of a structured method": {
			params:   relationsTestRawParams,
			response: relationsTestResponse,
			want:     `invalid selector flags: selector \"statement\" UnsetOnNotFound requires RawRequest`,
		},
		"selector flag in a structured response": {
			response: func() *funcapi.FunctionResponse {
				resp := relationsTestResponse()
				resp.RequiredParams = []funcapi.ParamConfig{{ID: "plan", AcceptsUnlisted: true}}
				return resp
			},
			want: `invalid selector flags: selector \"plan\" AcceptsUnlisted requires RawRequest`,
		},
		"unknown dependency": {
			response: func() *funcapi.FunctionResponse {
				resp := relationsTestResponse()
				resp.RequiredParams = []funcapi.ParamConfig{{ID: "plan", DependsOn: []string{"database"}}}
				return resp
			},
			want: "invalid selector dependencies",
		},
		"row link to an unknown column": {
			response: func() *funcapi.FunctionResponse {
				resp := relationsTestResponse()
				resp.RowLinks[0].Selections[1].Column = "queryId"
				return resp
			},
			want: "invalid row links",
		},
		"tree parent naming an unknown column": {
			response: func() *funcapi.FunctionResponse {
				resp := treeTestResponse()
				resp.Columns["node"].(map[string]any)["tree_parent"] = "parentId"
				return resp
			},
			want: `invalid tree parent: column \"node\" tree_parent names unknown column \"parentId\"`,
		},
		"tree parent without a unique key": {
			response: func() *funcapi.FunctionResponse {
				resp := treeTestResponse()
				resp.Columns["order"].(map[string]any)["unique_key"] = false
				return resp
			},
			want: "tree_parent requires a unique_key column",
		},
	} {
		t.Run(name, func(t *testing.T) {
			params := relationsTestParams
			if test.params != nil {
				params = test.params
			}
			method := funcapi.FunctionConfig{ID: "events", RequiredParams: relationsTestParams()}
			h := newFunctionInfoHarness(t, method, "shared", func(collectorapi.RuntimeJob) funcapi.MethodHandler {
				return &structuredInfoHandler{
					t:      t,
					params: func(context.Context, string) ([]funcapi.ParamConfig, error) { return params(), nil },
					handle: func(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
						return test.response()
					},
				}
			})
			got := h.call(t, nil, nil, 500)
			assert.Contains(t, string(got), test.want)
		})
	}
}

func treeTestResponse() *funcapi.FunctionResponse {
	return &funcapi.FunctionResponse{
		Columns: map[string]any{
			"order":  map[string]any{"index": 0, "name": "Order", "type": "integer", "unique_key": true},
			"node":   map[string]any{"index": 1, "name": "Node", "type": "string", "tree_parent": "parent"},
			"parent": map[string]any{"index": 2, "name": "Parent", "type": "integer"},
		},
		Data: [][]any{{1, "Hash Join", nil}, {2, "Seq Scan on orders", 1}},
	}
}

func TestFunctionTreeParent(t *testing.T) {
	method := funcapi.FunctionConfig{ID: "events", RequiredParams: relationsTestParams()}
	h := newFunctionInfoHarness(t, method, "shared", func(collectorapi.RuntimeJob) funcapi.MethodHandler {
		return &structuredInfoHandler{
			t:      t,
			params: relationsTestMethodParams,
			handle: func(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
				return treeTestResponse()
			},
		}
	})

	data := h.call(t, nil, nil, 200)
	assertFunctionInfoSchema(t, data, "data_response")
	var decoded struct {
		Columns map[string]map[string]any `json:"columns"`
	}
	require.NoError(t, json.Unmarshal(data, &decoded))
	assert.Equal(t, "parent", decoded.Columns["node"]["tree_parent"])
}

func TestFunctionRelationsSchema(t *testing.T) {
	method := funcapi.FunctionConfig{ID: "events", RequiredParams: relationsTestParams()}
	h := newFunctionInfoHarness(t, method, "shared", func(collectorapi.RuntimeJob) funcapi.MethodHandler {
		return &structuredInfoHandler{
			t:      t,
			params: relationsTestMethodParams,
			handle: func(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
				return relationsTestResponse()
			},
		}
	})
	data := h.call(t, nil, nil, 200)
	link := func(decoded map[string]any) map[string]any { return decoded["row_links"].([]any)[0].(map[string]any) }
	for name, change := range map[string]func(decoded map[string]any){
		"unknown link field": func(d map[string]any) { link(d)["arbitrary"] = true },
		"missing link name":  func(d map[string]any) { delete(link(d), "name") },
		"no source":          func(d map[string]any) { delete(selectionAt(link(d), 1), "column") },
		"two sources":        func(d map[string]any) { selectionAt(link(d), 1)["selection"] = "__job" },
		"no selections":      func(d map[string]any) { link(d)["selections"] = []any{} },
		"wrong selections":   func(d map[string]any) { link(d)["selections"] = "rowId" },
		"compare_with type": func(d map[string]any) {
			d["columns"].(map[string]any)["plan"].(map[string]any)["compare_with"] = 5
		},
		"tree_parent type": func(d map[string]any) {
			d["columns"].(map[string]any)["plan"].(map[string]any)["tree_parent"] = 5
		},
		"depends_on type": func(d map[string]any) {
			d["required_params"].([]any)[1].(map[string]any)["depends_on"] = "statement"
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Each mutation starts from the real emitted data response.
			var decoded map[string]any
			require.NoError(t, json.Unmarshal(data, &decoded))
			change(decoded)
			require.Error(t, functionInfoSchema(t, "data_response").Validate(decoded))
		})
	}
}

func TestControllerGroupSignatureSelectorRelations(t *testing.T) {
	for name, change := range map[string]func(*funcapi.ParamConfig){
		"depends on":         func(param *funcapi.ParamConfig) { param.DependsOn = []string{"statement"} },
		"dependency bounds":  func(param *funcapi.ParamConfig) { param.DependsOn = []string{"a", "bc"} },
		"unset on not found": func(param *funcapi.ParamConfig) { param.UnsetOnNotFound = true },
		"accepts unlisted":   func(param *funcapi.ParamConfig) { param.AcceptsUnlisted = true },
	} {
		t.Run(name, func(t *testing.T) {
			method := funcapi.FunctionConfig{ID: "events", RequiredParams: []funcapi.ParamConfig{
				{ID: "plan", DependsOn: []string{"ab", "c"}, Options: []funcapi.ParamOption{{ID: "auto"}}},
			}}
			before, err := controllerGroupSignature(methodGenerationShared, []funcapi.FunctionConfig{method})
			require.NoError(t, err)
			change(&method.RequiredParams[0])
			after, err := controllerGroupSignature(methodGenerationShared, []funcapi.FunctionConfig{method})
			require.NoError(t, err)
			require.NotEqual(t, before, after, "a changed selector contract must replace the published generation")
		})
	}
}

func decodeRelations(t *testing.T, payload []byte) (map[string]map[string]any, any) {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(payload, &decoded))
	params := make(map[string]map[string]any)
	for _, raw := range decoded["required_params"].([]any) {
		param := raw.(map[string]any)
		relations := make(map[string]any)
		for _, key := range []string{"depends_on", "unset_on_not_found", "accepts_unlisted"} {
			if value, ok := param[key]; ok {
				relations[key] = value
			}
		}
		if len(relations) != 0 {
			params[param["id"].(string)] = relations
		}
	}
	return params, decoded["row_links"]
}

func hasRequiredParam(t *testing.T, payload []byte, id string) bool {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(payload, &decoded))
	for _, raw := range decoded["required_params"].([]any) {
		if raw.(map[string]any)["id"] == id {
			return true
		}
	}
	return false
}

func selectionAt(link map[string]any, i int) map[string]any {
	return link["selections"].([]any)[i].(map[string]any)
}
