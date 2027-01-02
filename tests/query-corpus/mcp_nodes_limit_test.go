// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"reflect"
	"testing"
)

// The MCP tools that list nodes advertise cardinality_limit like every other metadata tool: no more nodes than the
// limit, and a note about the omitted ones. Three hosts carry a context of their own, so every call has three matches.
func TestMCPNodesCardinalityLimit(t *testing.T) {
	tools := map[string]string{
		"list_nodes":        "L8/mcp-list-nodes-limit",
		"get_nodes_details": "L8/mcp-nodes-details-limit",
	}
	for _, contract := range tools {
		registerContract(t, contract)
		registerContract(t, contract+"-note")
	}

	const total = 3
	ch := abFixture()
	ch.ID, ch.Context = "fixture.mcpnodes", "fixture.mcpnodes"
	guids := make([]string, total)
	for i := range guids {
		guids[i] = guid(13401 + i)
		pushLiveBurst(t, fmt.Sprintf("mcp-nodes-%d", i), guids[i], ch)
	}
	for i := range guids {
		weightsSettle(t, fmt.Sprintf("mcp-nodes-%d", i), guids[i], ch)
	}
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	for tool, contract := range tools {
		for id, limit := range []int{0, 1, total - 1, total, total + 1} {
			t.Run(fmt.Sprintf("%s/%d", tool, limit), func(t *testing.T) {
				args := map[string]any{"metrics": []string{ch.Context}}
				if tool == "get_nodes_details" {
					args["nodes"] = guids
				}
				if limit > 0 { // without the parameter the default is far above the three nodes
					args["cardinality_limit"] = limit
				}
				// each contract asks on its own, so a failed request counts against both
				call := func(t *testing.T) map[string]any {
					response := c023MCPPost(t, 10+id, "tools/call", map[string]any{"name": tool, "arguments": args}, init.Session)
					return c023MCPQueryDocument(t, response.Document)
				}

				want, wantInfo := total, any(nil)
				if limit > 0 && limit < total {
					want = limit
					wantInfo = map[string]any{"status": "truncated", "total_nodes": float64(total),
						"shown_nodes": float64(limit), "cardinality_limit": float64(limit)}
				}
				t.Run("nodes", func(t *testing.T) {
					trackContract(t, contract)
					nodes := call(t)["nodes"].([]any)
					seen := map[string]bool{}
					for _, raw := range nodes {
						seen[raw.(map[string]any)["machine_guid"].(string)] = true
					}
					for _, g := range guids {
						if want == total && !seen[g] {
							t.Errorf("%s does not list node %s: %v", tool, g, seen)
						}
					}
					if len(nodes) != want || len(seen) != want {
						t.Errorf("%s with the limit %d lists %d nodes, %d of them different, want %d", tool, limit, len(nodes), len(seen), want)
					}
				})
				t.Run("note", func(t *testing.T) {
					trackContract(t, contract+"-note")
					if got := call(t)["__nodes_info__"]; !reflect.DeepEqual(got, wantInfo) {
						t.Errorf("%s with the limit %d has the note %v, want %v", tool, limit, got, wantInfo)
					}
				})
			})
		}
	}
}
