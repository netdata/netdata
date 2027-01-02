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
	const nextSteps, instructions, toolNames = "CASE-023/mcp-next-steps-accepted", "CASE-023/mcp-instructions-example-complete",
		"CASE-023/mcp-schema-names-tools"
	for _, contract := range []string{nextSteps, instructions, toolNames} {
		registerContract(t, contract)
	}
	ch := weightsLimitChart("fixture.mcpguide", "fixture.mcpguide", []int{1, 2}, true)
	weightsSettle(t, "mcp-guide", guid(13441), ch)
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	t.Run("next-steps", func(t *testing.T) {
		trackContract(t, nextSteps)
		info := c023MCPQueryDocument(t, c023MCPPost(t, 2, "tools/call", map[string]any{
			"name": "get_metrics_details", "arguments": map[string]any{"metrics": []string{ch.Context}},
		}, init.Session).Document)["info"].(string)

		// Every suggestion is a line like:   - 'name: value, name: value' will ...
		suggestions := regexp.MustCompile(`(?m)^ +\S '(.*)' will `).FindAllStringSubmatch(info, -1)
		if len(suggestions) < 5 {
			t.Fatalf("get_metrics_details suggests %d calls, want at least 5: %q", len(suggestions), info)
		}
		for i, suggestion := range suggestions {
			arguments := map[string]any{"metric": ch.Context, "dimensions": []string{"d0000"}, "after": fixture.T0 + wSplit,
				"before": fixture.T0 + wRows, "points": 1, "time_group": "max", "group_by": []string{"dimension"},
				"aggregation": "max", "cardinality_limit": 10}
			text := regexp.MustCompile(`(^|, )(\w+): `).ReplaceAllString(suggestion[1], `$1"$2": `)
			if err := json.Unmarshal([]byte("{"+text+"}"), &arguments); err != nil {
				t.Errorf("suggestion %q is not a list of JSON arguments: %v", suggestion[1], err)
				continue
			}
			response := c023MCPCall(t, 10+i, init.Session, arguments).Document
			if problem, has := response["error"]; has {
				t.Errorf("query_metrics refuses the suggestion %q: %v", suggestion[1], problem)
			} else if c023MCPResult(t, response, "tools/call")["isError"] == true {
				t.Errorf("query_metrics fails on the suggestion %q: %v", suggestion[1], response)
			}
		}
	})

	tools := map[string]map[string]any{}
	for _, raw := range c023MCPResult(t, c023MCPPost(t, 30, "tools/list", map[string]any{}, init.Session).Document, "tools/list")["tools"].([]any) {
		tool := raw.(map[string]any)
		tools[tool["name"].(string)] = queryObject(t, tool, "inputSchema", "inputSchema")
	}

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
			for _, mention := range regexp.MustCompile(`'?(\w+_\w+)'? tool\b`).FindAllStringSubmatch(string(text), -1) {
				named++
				if tools[mention[1]] == nil {
					t.Errorf("the schema of %s names the tool %q, which does not exist", name, mention[1])
				}
			}
		}
		if named == 0 {
			t.Error("no schema names a tool")
		}
	})
}
