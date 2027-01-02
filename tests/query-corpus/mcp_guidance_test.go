// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/netdata/netdata/tests/query-corpus/fixture"
)

// The texts that the MCP server gives to an assistant suggest calls. The server has to accept them, so the tests
// take the suggestions out of the texts and try them.
func TestMCPGuidance(t *testing.T) {
	const groupings, filters = "CASE-023/mcp-next-steps-groupings", "CASE-023/mcp-next-steps-filters"
	const instructions, toolNames = "CASE-023/mcp-instructions-example-complete", "CASE-023/mcp-schema-names-tools"
	for _, contract := range []string{groupings, filters, instructions, toolNames} {
		registerContract(t, contract)
	}
	ch := weightsLimitChart("fixture.mcpguide", "fixture.mcpguide", []int{1, 2}, true)
	weightsSettle(t, "mcp-guide", guid(13441), ch)
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	tools := map[string]map[string]any{}
	for _, raw := range c023MCPResult(t, c023MCPPost(t, 30, "tools/list", map[string]any{}, init.Session).Document, "tools/list")["tools"].([]any) {
		tool := raw.(map[string]any)
		tools[tool["name"].(string)] = queryObject(t, tool, "inputSchema", "inputSchema")
	}

	// The suggestions are lines like:   - 'name: value, name: value' will ...
	t.Run("next-steps", func(t *testing.T) {
		info := c023MCPQueryDocument(t, c023MCPPost(t, 2, "tools/call", map[string]any{
			"name": "get_metrics_details", "arguments": map[string]any{"metrics": []string{ch.Context}},
		}, init.Session).Document)["info"].(string)
		properties := queryObject(t, tools["query_metrics"], "properties", "inputSchema.properties")
		suggestions := regexp.MustCompile(`(?m)^ +\S '(.*)' will `).FindAllStringSubmatch(info, -1)

		for _, c := range []struct {
			name, contract string
			expected       []string // what the suggestions have to cover
		}{
			{"groupings", groupings, []string{"dimension", "instance", "label"}},
			{"filters", filters, []string{"dimensions", "instances", "labels"}},
		} {
			t.Run(c.name, func(t *testing.T) {
				trackContract(t, c.contract)
				covered := map[string]bool{}
				for i, suggestion := range suggestions {
					if strings.HasPrefix(suggestion[1], "group_by") != (c.contract == groupings) {
						continue
					}
					suggested := map[string]any{}
					text := regexp.MustCompile(`(^|, )(\w+): `).ReplaceAllString(suggestion[1], `$1"$2": `)
					if err := json.Unmarshal([]byte("{"+text+"}"), &suggested); err != nil {
						t.Errorf("suggestion %q is not a list of JSON arguments: %v", suggestion[1], err)
						continue
					}
					arguments := map[string]any{"metric": ch.Context, "dimensions": []string{"d0000"}, "after": fixture.T0 + wSplit,
						"before": fixture.T0 + wRows, "points": 1, "time_group": "max", "group_by": []string{"dimension"},
						"aggregation": "max", "cardinality_limit": 10}
					for name, value := range suggested {
						if properties[name] == nil {
							t.Errorf("suggestion %q has the parameter %q, which query_metrics does not have", suggestion[1], name)
						}
						arguments[name] = value
						covered[name] = true
						if groups, ok := value.([]any); ok && name == "group_by" {
							for _, group := range groups {
								covered[group.(string)] = true
							}
						}
					}
					response := c023MCPCall(t, 10+i, init.Session, arguments).Document
					if problem, has := response["error"]; has {
						t.Errorf("query_metrics refuses the suggestion %q: %v", suggestion[1], problem)
					} else if c023MCPResult(t, response, "tools/call")["isError"] == true {
						t.Errorf("query_metrics fails on the suggestion %q: %v", suggestion[1], response)
					}
				}
				for _, name := range c.expected {
					if !covered[name] {
						t.Errorf("no suggestion that query_metrics can take has %q: %q", name, info)
					}
				}
			})
		}
	})

	t.Run("instructions-example", func(t *testing.T) {
		trackContract(t, instructions)
		text := c023MCPResult(t, init.Document, "initialize")["instructions"].(string)
		example := regexp.MustCompile(`(?s)\nquery_metrics\(\n(.*?)\n\)`).FindStringSubmatch(text)
		if example == nil {
			t.Fatal("the instructions have no example of query_metrics")
		}
		for _, parameter := range tools["query_metrics"]["required"].([]any) {
			if !strings.Contains("\n"+example[1], "\n  "+parameter.(string)+": ") {
				t.Errorf("the example of query_metrics has no %s, which is required: %q", parameter, example[1])
			}
		}
	})

	t.Run("schema-names-tools", func(t *testing.T) {
		trackContract(t, toolNames)
		named := 0
		for name, schema := range tools {
			text, err := json.Marshal(schema)
			if err != nil {
				t.Fatal(err)
			}
			// The texts say "Use 'list_nodes' to discover ..." and "... the list_functions tool ..."
			for _, mention := range regexp.MustCompile(`Use '(\w+)' to\b|'?(\w+_\w+)'? tool\b`).FindAllStringSubmatch(string(text), -1) {
				named++
				if tool := mention[1] + mention[2]; tools[tool] == nil {
					t.Errorf("the schema of %s names the tool %q, which does not exist", name, tool)
				}
			}
		}
		if named == 0 {
			t.Error("no schema names a tool")
		}
	})
}
