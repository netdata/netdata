// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"testing"
)

// A filter of the wrong type is refused. Without the filter the reply has everything, and nothing in it tells the
// caller that the filter was not used. It is easy to send: 'metrics' is a string in list_metrics and an array in
// get_metrics_details, 'nodes' is a string in list_nodes and an array in the other tools.
func TestMCPFilterTypes(t *testing.T) {
	for _, contract := range []string{"CASE-023/mcp-string-wrong-type", "CASE-023/mcp-string-empty",
		"CASE-023/mcp-function-columns-wrong-type", "CASE-023/mcp-function-conditions-wrong-type"} {
		registerContract(t, contract)
	}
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
		if tool == "query_metrics" {
			args = map[string]any{"metric": "fixture.none", "dimensions": []string{"d"}, "after": -60, "before": 0, "points": 1,
				"time_group": "max", "group_by": []string{"dimension"}, "aggregation": "max", "cardinality_limit": 10}
		}
		if parameter != "" {
			args[parameter] = value
		}
		return c023MCPPost(t, id, "tools/call", map[string]any{"name": tool, "arguments": args}, init.Session).Document
	}
	refused := func(t *testing.T, tool, parameter string, value any, want string) {
		t.Helper()
		label := fmt.Sprintf("%s of %s: %#v", parameter, tool, value)
		want = "The '" + parameter + "' parameter must be " + want
		if message := c023MCPAssertInvalidParams(t, call(t, tool, parameter, value), label); message != "" && message != want {
			t.Errorf("MCP %s error = %q, want %q", label, message, want)
		}
	}

	t.Run("string", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-string-wrong-type")
		for tool, parameters := range map[string][]string{
			"list_metrics":           {"metrics", "q"},
			"list_nodes":             {"nodes"},
			"list_raised_alerts":     {"alerts"},
			"list_running_alerts":    {"alerts"},
			"list_alert_transitions": {"cursor"},
			"query_metrics":          {"metric", "group_by_label"},
			"execute_function":       {"node", "function", "cursor", "direction", "q", "sort_column", "sort_order"},
		} {
			for _, parameter := range parameters {
				refused(t, tool, parameter, []string{"fixture"}, "a string, not array.")
				refused(t, tool, parameter, 5, "a string, not int.")
				refused(t, tool, parameter, true, "a string, not boolean.")
				refused(t, tool, parameter, map[string]any{"fixture": 1}, "a string, not object.")
			}
		}
	})

	t.Run("empty-string", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-string-empty")
		size := func(doc map[string]any, list string) int {
			switch items := doc[list].(type) {
			case []any:
				return len(items)
			case map[string]any:
				return len(items)
			}
			return 0
		}
		for _, c := range []struct{ tool, parameter, list string }{
			{"list_metrics", "metrics", "contexts"}, {"list_metrics", "q", "contexts"}, {"list_nodes", "nodes", "nodes"},
			{"list_running_alerts", "alerts", "alerts"},
		} {
			all := c023MCPQueryDocument(t, call(t, c.tool, "", nil))
			if size(all, c.list) == 0 && c.tool != "list_running_alerts" {
				t.Errorf("MCP %s without a filter has no %s: %v", c.tool, c.list, all)
			}
			for _, value := range []any{nil, ""} {
				if got, want := size(c023MCPQueryDocument(t, call(t, c.tool, c.parameter, value)), c.list), size(all, c.list); got != want {
					t.Errorf("MCP %s of %s: %#v returns %d %s, want %d as without a filter", c.parameter, c.tool, value, got, c.list, want)
				}
			}
		}
	})

	for parameter, items := range map[string]string{"columns": "strings", "conditions": "[column, operator, value] arrays"} {
		t.Run("function-"+parameter, func(t *testing.T) {
			trackContract(t, "CASE-023/mcp-function-"+parameter+"-wrong-type")
			refused(t, "execute_function", parameter, `["fixture"]`, "an array of "+items+", not string.")
			refused(t, "execute_function", parameter, 5, "an array of "+items+", not int.")
			refused(t, "execute_function", parameter, map[string]any{"fixture": 1}, "an array of "+items+", not object.")
			if parameter == "columns" {
				refused(t, "execute_function", parameter, []any{"fixture", 5}, "an array of "+items+".")
			}
		})
	}
}
