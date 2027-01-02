// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/netdata/netdata/tests/query-corpus/fixture"
)

// A number parameter with a value that is not a whole number is refused. The default of the parameter answers another
// question than the one asked, as 50 nodes when the caller wants "500". The parameters come from the schemas, so
// a new one is covered too.
func TestMCPNumberValues(t *testing.T) {
	for _, contract := range []string{"CASE-023/mcp-invalid-number", "CASE-023/mcp-number-whole-forms",
		"CASE-023/mcp-number-empty", "W/mcp-limit-minimum", "W/mcp-limit-maximum",
		"W/mcp-limit-above-maximum"} {
		registerContract(t, contract)
	}

	ch := weightsLimitChart("fixture.mcpnumber", "fixture.mcpnumber", []int{1, 2}, true)
	weightsSettle(t, "mcp-number", guid(13421), ch)
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	after, before := fixture.T0+wSplit, fixture.T0+wRows
	arguments := map[string]map[string]any{
		"query_metrics": {"metric": ch.Context, "dimensions": []string{"d0000"}, "after": after, "before": before,
			"points": 1, "time_group": "max", "group_by": []string{"dimension"}, "aggregation": "max", "cardinality_limit": 10},
		"get_metrics_details":    {"metrics": []string{ch.Context}},
		"get_nodes_details":      {"nodes": []string{guid(13421)}},
		"list_alert_transitions": {"status": []string{"CLEAR"}},
		"execute_function":       {"node": guid(13421), "function": "fixture"},
	}
	for _, tool := range []string{"find_correlated_metrics", "find_anomalous_metrics", "find_unstable_metrics"} {
		arguments[tool] = map[string]any{"metrics": []string{ch.Context}, "after": after, "before": before}
	}
	id := 1
	call := func(t *testing.T, tool, parameter string, value any) map[string]any {
		id++
		args := map[string]any{}
		for k, v := range arguments[tool] {
			args[k] = v
		}
		if parameter != "" {
			args[parameter] = value
		}
		return c023MCPPost(t, id, "tools/call", map[string]any{"name": tool, "arguments": args}, init.Session).Document
	}

	t.Run("invalid", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-invalid-number")
		tools := c023MCPResult(t, c023MCPPost(t, 2, "tools/list", map[string]any{}, init.Session).Document, "tools/list")["tools"].([]any)
		checked := 0
		for _, raw := range tools {
			tool := raw.(map[string]any)
			schema := queryObject(t, tool, "inputSchema", "inputSchema")
			for parameter, raw := range queryObject(t, schema, "properties", "inputSchema.properties") {
				if raw.(map[string]any)["type"] != "number" {
					continue
				}
				checked++
				for _, value := range []any{"abc", "10", " ", 1.5, true, []any{10}, map[string]any{"value": 10}} {
					label := fmt.Sprintf("%s of %s: %#v", parameter, tool["name"], value)
					message := c023MCPAssertInvalidParams(t, call(t, tool["name"].(string), parameter, value), label)
					if want := parameter + " must be a whole number"; message != "" && message != want {
						t.Errorf("MCP %s error = %q, want %q", label, message, want)
					}
				}
			}
		}
		if checked < 10 {
			t.Errorf("tools/list advertises %d number parameters, want at least 10", checked)
		}
	})

	t.Run("whole-forms", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-number-whole-forms")
		for _, points := range []string{"2", "2.0", "2e0"} {
			doc := c023MCPQueryDocument(t, call(t, "query_metrics", "points", json.RawMessage(points)))
			if rows := queryObject(t, doc, "result", "query result")["data"].([]any); len(rows) != 2 {
				t.Errorf("MCP points %s returns %d points, want 2", points, len(rows))
			}
		}
	})

	t.Run("empty", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-number-empty")
		for _, c := range []struct{ tool, parameter, reply string }{
			{"find_unstable_metrics", "cardinality_limit", "results"}, {"query_metrics", "tier", "result"},
		} {
			want := c023MCPQueryDocument(t, call(t, c.tool, "", nil))[c.reply]
			for _, value := range []any{nil, ""} {
				if got := c023MCPQueryDocument(t, call(t, c.tool, c.parameter, value))[c.reply]; want == nil || !reflect.DeepEqual(got, want) {
					t.Errorf("MCP %s of %s: %#v returns %v, want %v as without it", c.parameter, c.tool, value, got, want)
				}
			}
		}
	})

	weightsTools := []string{"find_correlated_metrics", "find_anomalous_metrics", "find_unstable_metrics"}
	refusedLimit := func(t *testing.T, tool string, limit int) {
		t.Helper()
		label := fmt.Sprintf("cardinality_limit %d of %s", limit, tool)
		message := c023MCPAssertInvalidParams(t, call(t, tool, "cardinality_limit", limit), label)
		if message != "" && !strings.HasPrefix(message, "cardinality_limit must be ") {
			t.Errorf("MCP %s error = %q, want it to name the parameter", label, message)
		}
	}
	t.Run("weights-limit-minimum", func(t *testing.T) {
		trackContract(t, "W/mcp-limit-minimum")
		for _, tool := range weightsTools {
			refusedLimit(t, tool, -1)
			refusedLimit(t, tool, 0)
		}
	})

	t.Run("weights-limit-maximum", func(t *testing.T) {
		trackContract(t, "W/mcp-limit-maximum")
		for _, tool := range weightsTools {
			c023MCPQueryDocument(t, call(t, tool, "cardinality_limit", 500))
		}
	})

	t.Run("weights-limit-above-maximum", func(t *testing.T) {
		trackContract(t, "W/mcp-limit-above-maximum")
		for _, tool := range weightsTools {
			refusedLimit(t, tool, 501)
		}
	})
}
