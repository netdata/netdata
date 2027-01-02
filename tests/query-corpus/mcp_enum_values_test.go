// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"reflect"
	"slices"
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
	type behavior struct {
		contract string // the suffix of the contract
		values   []accepted
	}
	parameters := []struct {
		tool, name, contract string
		arguments            map[string]any
		advertised           []string
		invalid              []any
		accepted             []behavior
		echo                 func(t *testing.T, doc map[string]any) any
	}{
		{
			tool: "query_metrics", name: "group_by", contract: "CASE-023/mcp-group-by", arguments: queryMetrics,
			advertised: []string{"dimension", "instance", "node", "label"},
			invalid: []any{[]any{"bogus"}, []any{"dimension", "bogus"}, []any{"dimension bogus"}, []any{"Dimension"},
				[]any{" "}, []any{"node\x00bogus"}},
			accepted: []behavior{
				{"accepted", []accepted{{[]any{"dimension"}, []any{"dimension"}}, {[]any{"instance"}, []any{"instance"}},
					{[]any{"node"}, []any{"node"}}, {[]any{"label"}, []any{"label"}}, {[]any{"context"}, []any{"context"}}}},
				{"list", []accepted{{[]any{"node", "dimension"}, []any{"dimension", "node"}},
					{[]any{"dimension node"}, []any{"dimension", "node"}}, {[]any{"node instance  dimension"}, []any{"dimension", "instance", "node"}}}},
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
			// "debug" makes the reply echo the options of the query, which always has "absolute" and "unaligned" over
			// MCP. The defaults are seen in the units, without it.
			accepted: []behavior{
				{"accepted", []accepted{{"percentage debug", []any{"absolute", "percentage", "unaligned"}},
					{"absolute debug", []any{"absolute", "unaligned"}}, {"absolute-sum debug", []any{"absolute", "unaligned"}},
					{"display-absolute debug", []any{"absolute", "display_absolute", "unaligned"}},
					{"all-dimensions debug", []any{"absolute", "unaligned", "all-dimensions"}},
					{"unaligned debug", []any{"absolute", "unaligned"}}}},
				{"list", []accepted{{" display-absolute  percentage  debug ", []any{"absolute", "display_absolute", "percentage", "unaligned"}},
					{"percentage,all-dimensions,debug", []any{"absolute", "percentage", "unaligned", "all-dimensions"}},
					{"all-dimensions|display-absolute|debug", []any{"absolute", "display_absolute", "unaligned", "all-dimensions"}}}},
				{"default", []accepted{{nil, "units"}, {"", "units"}, {"  ", "units"}}},
			},
			echo: func(t *testing.T, doc map[string]any) any {
				view := queryObject(t, doc, "view", "query view")
				units := queryStrictOneUnit(t, view["units"], "query view.units")
				if doc["request"] == nil {
					return units
				}
				var echoed []any
				for _, name := range queryObject(t, doc, "request", "query request")["options"].([]any) {
					switch name {
					case "absolute", "display_absolute", "percentage", "unaligned", "all-dimensions":
						echoed = append(echoed, name)
					}
				}
				if got, want := units == "%", slices.Contains(echoed, any("percentage")); got != want {
					t.Errorf("MCP options %v give the units %q", echoed, units)
				}
				return echoed
			},
		},
		{
			tool: "find_correlated_metrics", name: "method", contract: "W/mcp-method",
			arguments: map[string]any{"metrics": []string{ch.Context},
				"after": fixture.T0 + wSplit, "before": fixture.T0 + wRows},
			advertised: []string{"ks2", "volume"},
			invalid:    []any{"bogus", "KS2", "ks2 ", "ks2\x00", 5, true, []any{"ks2"}, map[string]any{}},
			accepted: []behavior{
				{"accepted", []accepted{{"volume", "volume"}, {"ks2", "ks2"}}},
				{"default", []accepted{{nil, "volume"}, {"", "volume"}}},
			},
			echo: func(t *testing.T, doc map[string]any) any {
				return queryObject(t, doc, "metadata", "weights metadata")["method"]
			},
		},
		{
			tool: "list_alert_transitions", name: "status", contract: "CASE-023/mcp-alert-status",
			arguments:  map[string]any{},
			advertised: []string{"CRITICAL", "WARNING", "CLEAR", "UNDEFINED", "UNINITIALIZED", "REMOVED"},
			invalid:    []any{[]any{"BOGUS"}, []any{"WARNING", "BOGUS"}, []any{"RAISED"}, []any{"CLEAR\x00"}, []any{" "}},
			accepted: []behavior{
				{"accepted", []accepted{{[]any{"CRITICAL"}, true}, {[]any{"WARNING"}, true}, {[]any{"CLEAR"}, true},
					{[]any{"UNDEFINED"}, true}, {[]any{"UNINITIALIZED"}, true}, {[]any{"REMOVED"}, true},
					{[]any{"CRITICAL", "WARNING", "CLEAR", "UNDEFINED", "UNINITIALIZED", "REMOVED"}, true}}},
				{"case", []accepted{{[]any{"critical"}, true}, {[]any{"Warning"}, true}, {[]any{"clear"}, true},
					{[]any{"undefined"}, true}, {[]any{"uninitialized"}, true}, {[]any{"removed"}, true}}},
			},
			echo: func(t *testing.T, doc map[string]any) any {
				_, ok := doc["transitions"].([]any)
				return ok
			},
		},
	}
	for _, p := range parameters {
		registerContract(t, p.contract+"-invalid")
		for _, b := range p.accepted {
			registerContract(t, p.contract+"-"+b.contract)
		}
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
			// without a key the query drops "label" from the grouping
			if names, ok := value.([]any); ok && slices.Contains(names, any("label")) {
				arguments["group_by_label"] = "key"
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
		for _, b := range p.accepted {
			t.Run(p.name+"-"+b.contract, func(t *testing.T) {
				trackContract(t, p.contract+"-"+b.contract)
				for _, a := range b.values {
					response := call(t, a.value)
					// a second text follows the data when they are grouped by instance
					if result := c023MCPResult(t, response, "tools/call"); strings.Contains(fmt.Sprint(a.value), "instance") {
						result["content"] = result["content"].([]any)[:1]
					}
					if got := p.echo(t, c023MCPQueryDocument(t, response)); !reflect.DeepEqual(got, a.echo) {
						t.Errorf("MCP %s %#v is used as %v, want %v", p.name, a.value, got, a.echo)
					}
				}
			})
		}
	}
}
