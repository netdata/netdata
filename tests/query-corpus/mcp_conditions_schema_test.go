// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import "testing"

// mcpSchemaAccepts validates a value against the part of JSON Schema that the schema of conditions uses.
func mcpSchemaAccepts(schema map[string]any, value any) bool {
	matches := func(alternatives []any) int {
		n := 0
		for _, alternative := range alternatives {
			if mcpSchemaAccepts(alternative.(map[string]any), value) {
				n++
			}
		}
		return n
	}
	if one, ok := schema["oneOf"].([]any); ok && matches(one) != 1 {
		return false
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && matches(anyOf) == 0 {
		return false
	}
	if enum, ok := schema["enum"].([]any); ok {
		found := false
		for _, allowed := range enum {
			found = found || allowed == value
		}
		if !found {
			return false
		}
	}
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			if items, ok := schema["items"].(map[string]any); ok && !mcpSchemaAccepts(items, item) {
				return false
			}
		}
		return schema["type"] == nil || schema["type"] == "array"
	case string:
		return schema["type"] == nil || schema["type"] == "string"
	case float64:
		return schema["type"] == nil || schema["type"] == "number"
	case bool:
		return schema["type"] == nil || schema["type"] == "boolean"
	}
	return false
}

// A client that validates the arguments of a call has to be able to send a condition to execute_function.
func TestMCPConditionsSchema(t *testing.T) {
	const valid, invalid = "CASE-023/mcp-conditions-schema", "CASE-023/mcp-conditions-schema-invalid"
	registerContract(t, valid)
	registerContract(t, invalid)
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	var conditions map[string]any
	for _, raw := range c023MCPResult(t, c023MCPPost(t, 2, "tools/list", map[string]any{}, init.Session).Document, "tools/list")["tools"].([]any) {
		if tool := raw.(map[string]any); tool["name"] == "execute_function" {
			schema := queryObject(t, tool, "inputSchema", "inputSchema")
			conditions = queryObject(t, queryObject(t, schema, "properties", "inputSchema.properties"), "conditions", "conditions")
		}
	}
	t.Run("valid", func(t *testing.T) {
		trackContract(t, valid)
		for _, value := range []any{
			[]any{[]any{"Name", "==", "nginx"}}, []any{[]any{"CPU", ">=", 1.5}, []any{"Running", "!=", true}},
			[]any{[]any{"*", "match", "*error*|*fail*"}},
		} {
			if !mcpSchemaAccepts(conditions, value) {
				t.Errorf("the schema of conditions refuses %v: %v", value, conditions)
			}
		}
	})
	t.Run("invalid", func(t *testing.T) {
		trackContract(t, invalid)
		for _, value := range []any{"Name == nginx", []any{"Name", "==", "nginx"}, []any{[]any{"Name", "==", []any{"nginx"}}}} {
			if mcpSchemaAccepts(conditions, value) {
				t.Errorf("the schema of conditions accepts %v", value)
			}
		}
	})
}
