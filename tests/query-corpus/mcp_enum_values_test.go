// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/netdata/netdata/tests/query-corpus/fixture"
)

// The MCP parameters that take names from a fixed set refuse a name they do not know. The parsers behind them skip it
// or use the default, so the reply would answer another question than the one asked. CASE-023 has the same checks for
// the time_group and aggregation of query_metrics.
func TestMCPEnumValues(t *testing.T) {
	ch := weightsLimitChart("fixture.mcpenum", "fixture.mcpenum", []int{1, 2}, true)
	queryMetrics := map[string]any{
		"metric": ch.Context, "dimensions": []string{"d0000"}, "after": fixture.T0 + wSplit, "before": fixture.T0 + wRows,
		"points": 1, "time_group": "max", "group_by": []string{"dimension"}, "aggregation": "max", "cardinality_limit": 10,
		"options": "debug", // the reply echoes the request
	}

	type accepted struct {
		value any
		echo  any
	}
	parameters := []struct {
		tool, name, contract string
		arguments            map[string]any
		advertised           []string
		invalid              []any
		accepted             []accepted
		echo                 func(t *testing.T, doc map[string]any) any
	}{
		{
			tool: "query_metrics", name: "group_by", contract: "CASE-023/mcp-group-by", arguments: queryMetrics,
			advertised: []string{"dimension", "instance", "node", "label"},
			invalid: []any{[]any{"bogus"}, []any{"dimension", "bogus"}, []any{"dimension bogus"}, []any{"Dimension"},
				[]any{" "}, []any{"node\x00bogus"}},
			accepted: []accepted{
				{[]any{"dimension"}, []any{"dimension"}}, {[]any{"node", "dimension"}, []any{"dimension", "node"}},
				{[]any{"dimension node"}, []any{"dimension", "node"}}, {[]any{"context"}, []any{"context"}},
			},
			echo: func(t *testing.T, doc map[string]any) any {
				request := queryObject(t, doc, "request", "query request")
				aggregations := queryObject(t, request, "aggregations", "query request.aggregations")
				return aggregations["metrics"].([]any)[0].(map[string]any)["group_by"]
			},
		},
		{
			tool: "query_metrics", name: "options", contract: "CASE-023/mcp-query-options", arguments: queryMetrics,
			advertised: []string{"percentage", "absolute", "absolute-sum", "display-absolute", "all-dimensions"},
			invalid: []any{"bogus", "percentage bogus", "Percentage", "percentage\x00 bogus", 5, true,
				[]any{"percentage"}, map[string]any{"percentage": true}},
			accepted: []accepted{
				{nil, false}, {"", false}, {"  ", false}, {"absolute", false}, {"percentage", true},
				{" absolute-sum  percentage ", true}, {"percentage,all-dimensions", true}, {"unaligned|percentage", true},
			},
			echo: func(t *testing.T, doc map[string]any) any {
				view := queryObject(t, doc, "view", "query view")
				return queryStrictOneUnit(t, view["units"], "query view.units") == "%"
			},
		},
		{
			tool: "find_correlated_metrics", name: "method", contract: "W/mcp-method",
			arguments: map[string]any{"metrics": []string{ch.Context},
				"after": fixture.T0 + wSplit, "before": fixture.T0 + wRows},
			advertised: []string{"ks2", "volume"},
			invalid:    []any{"bogus", "KS2", "ks2 ", "ks2\x00", 5, true, []any{"ks2"}, map[string]any{}},
			accepted:   []accepted{{nil, "volume"}, {"", "volume"}, {"volume", "volume"}, {"ks2", "ks2"}},
			echo: func(t *testing.T, doc map[string]any) any {
				return queryObject(t, doc, "metadata", "weights metadata")["method"]
			},
		},
		{
			tool: "list_alert_transitions", name: "status", contract: "CASE-023/mcp-alert-status",
			arguments:  map[string]any{},
			advertised: []string{"CRITICAL", "WARNING", "CLEAR", "UNDEFINED", "UNINITIALIZED", "REMOVED"},
			invalid:    []any{[]any{"BOGUS"}, []any{"WARNING", "BOGUS"}, []any{"RAISED"}, []any{"CLEAR\x00"}, []any{" "}},
			accepted: []accepted{
				{[]any{"CRITICAL", "WARNING", "CLEAR", "UNDEFINED", "UNINITIALIZED", "REMOVED"}, true}, {[]any{"warning"}, true},
			},
			echo: func(t *testing.T, doc map[string]any) any {
				_, ok := doc["transitions"].([]any)
				return ok
			},
		},
	}
	for _, p := range parameters {
		registerContract(t, p.contract+"-invalid")
		registerContract(t, p.contract+"-accepted")
	}

	weightsSettle(t, "mcp-enum", guid(13411), ch)
	init := c023MCPPost(t, 1, "initialize", map[string]any{
		"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "query-corpus", "version": "1"},
	}, "")
	c023MCPNotify(t, "notifications/initialized", map[string]any{}, init.Session)

	id := 1
	for _, p := range parameters {
		call := func(t *testing.T, value any) map[string]any {
			id++
			arguments := map[string]any{p.name: value}
			for k, v := range p.arguments {
				if k != p.name {
					arguments[k] = v
				}
			}
			return c023MCPPost(t, id, "tools/call", map[string]any{"name": p.tool, "arguments": arguments}, init.Session).Document
		}

		t.Run(p.name+"-invalid", func(t *testing.T) {
			trackContract(t, p.contract+"-invalid")
			for _, value := range p.invalid {
				message := c023MCPAssertInvalidParams(t, call(t, value), fmt.Sprintf("%s %#v", p.name, value))
				if want := "'" + p.name + "'. Use one of: '" + strings.Join(p.advertised, "', '") + "'."; message != "" && !strings.HasSuffix(message, want) {
					t.Errorf("MCP %s %#v error = %q, want it to end with %q", p.name, value, message, want)
				}
			}
		})
		t.Run(p.name+"-accepted", func(t *testing.T) {
			trackContract(t, p.contract+"-accepted")
			for _, a := range p.accepted {
				if got := p.echo(t, c023MCPQueryDocument(t, call(t, a.value))); !reflect.DeepEqual(got, a.echo) {
					t.Errorf("MCP %s %#v is used as %v, want %v", p.name, a.value, got, a.echo)
				}
			}
		})
	}
}
