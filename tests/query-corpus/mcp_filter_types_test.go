// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// A filter of the wrong type is refused. Without the filter the reply has everything, and nothing in it tells the
// caller that the filter was not used. It is easy to send: 'metrics' is a string in list_metrics and an array in
// get_metrics_details, 'nodes' is a string in list_nodes and an array in the other tools.
func TestMCPFilterTypes(t *testing.T) {
	stringParameters := map[string][]string{
		"list_metrics":           {"metrics", "q"},
		"list_nodes":             {"nodes"},
		"list_raised_alerts":     {"alerts"},
		"list_running_alerts":    {"alerts"},
		"list_alert_transitions": {"cursor"},
		"query_metrics":          {"metric", "group_by_label"},
		"execute_function":       {"node", "function", "cursor", "direction", "q", "sort_column", "sort_order"},
	}
	contract := func(tool, claim string) string {
		return "CASE-023/mcp-" + strings.ReplaceAll(tool, "_", "-") + "-" + claim
	}
	for tool := range stringParameters {
		registerContract(t, contract(tool, "string-wrong-type"))
	}
	for _, name := range []string{"CASE-023/mcp-string-embedded-nul", contract("list_metrics", "empty-filter"),
		contract("list_nodes", "empty-filter"), "CASE-023/mcp-function-direction-empty", "CASE-023/mcp-function-sort-order-empty",
		"CASE-023/mcp-function-columns-wrong-type", "CASE-023/mcp-function-columns-embedded-nul",
		"CASE-023/mcp-function-conditions-wrong-type", "CASE-023/mcp-function-conditions-embedded-nul"} {
		registerContract(t, name)
	}
	const host = "mcp-filter"
	weightsSettle(t, host, guid(13442), weightsLimitChart("fixture.mcpfilter", "fixture.mcpfilter", []int{1, 2}, true))
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	id := 1
	call := func(t *testing.T, tool, parameter string, value any) map[string]any {
		id++
		args := map[string]any{}
		if tool == "execute_function" {
			args["node"], args["function"] = "no-such-node", "fixture"
		}
		if tool == "list_metrics" { // the contexts of this host do not change during the test
			args["nodes"] = []string{host}
		}
		if tool == "query_metrics" {
			args = map[string]any{"metric": "fixture.none", "dimensions": []string{"d"}, "after": -60, "before": 0, "points": 1,
				"time_group": "max", "group_by": []string{"dimension"}, "aggregation": "max", "cardinality_limit": 10}
		}
		if parameter != "" {
			args[parameter] = value
		}
		return c023MCPPost(t, id, "tools/call", map[string]any{"name": tool, "arguments": args}, init.Session).Document
	}
	refusedWith := func(t *testing.T, tool, parameter string, value any, want string) {
		t.Helper()
		label := fmt.Sprintf("%s of %s: %#v", parameter, tool, value)
		if message := c023MCPAssertInvalidParams(t, call(t, tool, parameter, value), label); message != "" && message != want {
			t.Errorf("MCP %s error = %q, want %q", label, message, want)
		}
	}
	refused := func(t *testing.T, tool, parameter string, value any, want string) {
		t.Helper()
		refusedWith(t, tool, parameter, value, "The '"+parameter+"' parameter must "+want)
	}

	for tool, parameters := range stringParameters {
		t.Run("string-"+tool, func(t *testing.T) {
			trackContract(t, contract(tool, "string-wrong-type"))
			for _, parameter := range parameters {
				refused(t, tool, parameter, []string{"fixture"}, "be a string, not array.")
				refused(t, tool, parameter, 5, "be a string, not int.")
				refused(t, tool, parameter, true, "be a string, not boolean.")
				refused(t, tool, parameter, map[string]any{"fixture": 1}, "be a string, not object.")
			}
		})
	}

	t.Run("string-embedded-nul", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-string-embedded-nul")
		for tool, parameters := range stringParameters {
			for _, parameter := range parameters {
				refused(t, tool, parameter, "\x00fixture", "not contain NUL characters.")
				refused(t, tool, parameter, "fixture\x00", "not contain NUL characters.")
			}
		}
	})

	// The reply without a filter is the reference: the names in it, in any order.
	names := func(t *testing.T, doc map[string]any, list string) []string {
		t.Helper()
		var found []string
		switch items := doc[list].(type) {
		case []any:
			for _, item := range items {
				if node, ok := item.(map[string]any); ok {
					item = node["machine_guid"]
				}
				found = append(found, fmt.Sprint(item))
			}
		case map[string]any: // more contexts than the limit: a list of names for each category
			for category, item := range items {
				found = append(found, fmt.Sprint(category, item))
			}
		}
		if len(found) == 0 {
			t.Fatalf("MCP reply has no %s: %v", list, doc)
		}
		slices.Sort(found)
		return found
	}
	for _, c := range []struct {
		tool, list string
		parameters []string
	}{{"list_metrics", "contexts", []string{"metrics", "q"}}, {"list_nodes", "nodes", []string{"nodes"}}} {
		t.Run("empty-"+c.tool, func(t *testing.T) {
			trackContract(t, contract(c.tool, "empty-filter"))
			all := names(t, c023MCPQueryDocument(t, call(t, c.tool, "", nil)), c.list)
			for _, parameter := range c.parameters {
				for _, value := range []any{nil, ""} {
					if got := names(t, c023MCPQueryDocument(t, call(t, c.tool, parameter, value)), c.list); !slices.Equal(got, all) {
						t.Errorf("MCP %s of %s: %#v returns %v, want %v as without a filter", parameter, c.tool, value, got, all)
					}
				}
			}
		})
	}

	// An empty string is not one of the options of an enum parameter.
	for parameter, want := range map[string]string{
		"direction":  "Invalid direction: ''. Valid options are 'forward' or 'backward'.",
		"sort_order": "Invalid sort_order: ''. Valid options are 'asc' or 'desc'.",
	} {
		t.Run("empty-"+parameter, func(t *testing.T) {
			trackContract(t, contract("function_"+parameter, "empty"))
			response := call(t, "execute_function", parameter, "")
			failure, _ := response["error"].(map[string]any)
			if failure["code"] != -32600.0 || failure["message"] != want {
				t.Errorf("MCP empty %s returns %v, want error -32600 %q", parameter, response, want)
			}
		})
	}

	for parameter, items := range map[string]string{"columns": "strings", "conditions": "[column, operator, value] arrays"} {
		t.Run("function-"+parameter, func(t *testing.T) {
			trackContract(t, "CASE-023/mcp-function-"+parameter+"-wrong-type")
			refused(t, "execute_function", parameter, `["fixture"]`, "be an array of "+items+", not string.")
			refused(t, "execute_function", parameter, 5, "be an array of "+items+", not int.")
			refused(t, "execute_function", parameter, map[string]any{"fixture": 1}, "be an array of "+items+", not object.")
			if parameter == "columns" {
				refused(t, "execute_function", parameter, []any{"fixture", 5}, "be an array of "+items+".")
			} else {
				refusedWith(t, "execute_function", parameter, []any{"fixture"},
					"Invalid condition format at index 0. Expected [column, operator, value]")
			}
		})
	}

	t.Run("function-columns-embedded-nul", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-function-columns-embedded-nul")
		refused(t, "execute_function", "columns", []string{"fixture", "fixture\x00hidden"}, "not contain NUL characters.")
	})

	t.Run("function-conditions-embedded-nul", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-function-conditions-embedded-nul")
		for _, condition := range [][]string{{"fixture\x00hidden", "==", "x"}, {"fixture", "==\x00", "x"}, {"fixture", "==", "x\x00hidden"}} {
			refused(t, "execute_function", "conditions", []any{condition}, "not contain NUL characters.")
		}
	})
}
