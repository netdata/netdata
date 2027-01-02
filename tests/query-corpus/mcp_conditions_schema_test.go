// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import "testing"

// mcpSchemaAccepts validates a value against the part of JSON Schema that the schema of conditions uses. Validators
// older than the 2020-12 draft do not know prefixItems: they ignore it and apply items to every item of the array.
func mcpSchemaAccepts(schema map[string]any, value any, knowsPrefixItems bool) bool {
	kind := "null"
	switch value.(type) {
	case []any:
		kind = "array"
	case map[string]any:
		kind = "object"
	case string:
		kind = "string"
	case float64:
		kind = "number"
	case bool:
		kind = "boolean"
	}
	oneOf := func(allowed []any, wanted any) bool {
		for _, one := range allowed {
			if one == wanted {
				return true
			}
		}
		return false
	}
	switch types := schema["type"].(type) {
	case string:
		if types != kind {
			return false
		}
	case []any:
		if !oneOf(types, kind) {
			return false
		}
	}
	if enum, ok := schema["enum"].([]any); ok && !oneOf(enum, value) {
		return false
	}
	for keyword, wanted := range map[string]int{"oneOf": 1, "anyOf": 0} {
		if alternatives, ok := schema[keyword].([]any); ok {
			matches := 0
			for _, alternative := range alternatives {
				if mcpSchemaAccepts(alternative.(map[string]any), value, knowsPrefixItems) {
					matches++
				}
			}
			if matches == 0 || wanted != 0 && matches != wanted {
				return false
			}
		}
	}
	list, ok := value.([]any)
	if !ok {
		return true
	}
	if limit, ok := schema["minItems"].(float64); ok && len(list) < int(limit) {
		return false
	}
	if limit, ok := schema["maxItems"].(float64); ok && len(list) > int(limit) {
		return false
	}
	prefix, _ := schema["prefixItems"].([]any)
	for i, item := range list {
		itemSchema, ok := schema["items"].(map[string]any)
		if knowsPrefixItems && i < len(prefix) {
			itemSchema, ok = prefix[i].(map[string]any)
		}
		if ok && !mcpSchemaAccepts(itemSchema, item, knowsPrefixItems) {
			return false
		}
	}
	return true
}

// A client that validates the arguments of a call has to be able to send every condition that execute_function takes,
// and to refuse what the tool refuses.
func TestMCPConditionsSchema(t *testing.T) {
	const prefix = "CASE-023/mcp-conditions-schema-"
	condition := func(items ...any) any { return []any{items} }
	valid := map[string][]any{
		"string-value":  {condition("Name", "==", "nginx"), condition("*", "match", "*error*|*fail*"), condition("Name", "not match", "")},
		"number-value":  {condition("CPU", ">=", 1.5), condition("CPU", "<", 0.0)},
		"boolean-value": {condition("Running", "!=", true), condition("Running", "==", false)},
	}
	// The tool refuses these conditions too. Of the others it takes an array or an object as the value, as its text.
	refusedByTool := map[string][]any{
		"bare-condition": {[]any{"Name", "==", "nginx"}},
		"length":         {condition(), condition("Name"), condition("Name", "=="), condition("Name", "==", "nginx", "nginx")},
		"column-type":    {condition(5.0, "==", "nginx"), condition(nil, "==", "nginx"), condition([]any{"Name"}, "==", "nginx")},
		"operator":       {condition("Name", "=", "nginx"), condition("Name", "contains", "nginx"), condition("Name", 5.0, "nginx")},
		"null-value":     {condition("User", "==", nil)},
	}
	invalid := map[string][]any{
		"not-an-array": {"Name == nginx", `[["Name", "==", "nginx"]]`},
		"value-type":   {condition("Name", "==", []any{"nginx"}), condition("Name", "==", map[string]any{"name": "nginx"})},
	}
	for name, values := range refusedByTool {
		invalid[name] = values
	}
	for _, names := range []map[string][]any{valid, invalid} {
		for name := range names {
			registerContract(t, prefix+name)
		}
	}
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	var schema map[string]any
	for _, raw := range c023MCPResult(t, c023MCPPost(t, 2, "tools/list", map[string]any{}, init.Session).Document, "tools/list")["tools"].([]any) {
		if tool := raw.(map[string]any); tool["name"] == "execute_function" {
			input := queryObject(t, tool, "inputSchema", "inputSchema")
			schema = queryObject(t, queryObject(t, input, "properties", "inputSchema.properties"), "conditions", "conditions")
		}
	}
	// The tool reads the conditions before it looks for the node, so the error tells whether it took them.
	id := 2
	call := func(t *testing.T, conditions any) map[string]any {
		id++
		return c023MCPPost(t, id, "tools/call", map[string]any{"name": "execute_function", "arguments": map[string]any{
			"node": "no-such-node", "function": "fixture", "conditions": conditions}}, init.Session).Document
	}
	for name, values := range valid {
		t.Run(name, func(t *testing.T) {
			trackContract(t, prefix+name)
			for _, value := range values {
				for _, knowsPrefixItems := range []bool{true, false} {
					if !mcpSchemaAccepts(schema, value, knowsPrefixItems) {
						t.Errorf("the schema refuses %v (prefixItems known: %v): %v", value, knowsPrefixItems, schema)
					}
				}
				failure, _ := call(t, value)["error"].(map[string]any)
				if failure["message"] != "Node not found: no-such-node" {
					t.Errorf("execute_function does not take %v: %v", value, failure)
				}
			}
		})
	}
	for name, values := range invalid {
		t.Run(name, func(t *testing.T) {
			trackContract(t, prefix+name)
			for _, value := range values {
				if mcpSchemaAccepts(schema, value, true) {
					t.Errorf("the schema accepts %v: %v", value, schema)
				}
			}
			for _, value := range refusedByTool[name] {
				c023MCPAssertInvalidParams(t, call(t, value), "conditions")
			}
		})
	}
}
