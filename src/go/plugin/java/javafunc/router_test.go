// SPDX-License-Identifier: GPL-3.0-or-later

package javafunc

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
)

type fixture struct{ reads int }

func (f *fixture) Applications() []Application {
	f.reads++
	return []Application{{Name: "checkout.jar", Instance: "instance", PID: 12, Status: "Collecting", HTTP: "Collecting", Pools: "1 observed", LastSample: "2026-01-03T00:00:00Z", Restart: true}}
}

func TestReadOnlyProtocol(t *testing.T) {
	schema := functionSchema(t)
	for name, test := range map[string]struct {
		command, access, status string
		reads                   int
	}{
		"table":               {Name, "0x13", "200", 1},
		"info":                {Name + " info", "0xffff", "200", 0},
		"Cloud live info":     {Name + " info after:-900 before:0", "0x13", "200", 0},
		"Cloud fixed period":  {Name + " info after:1750000000 before:1750000900", "0x13", "200", 0},
		"info single bound":   {Name + " info before:0", "0x13", "200", 0},
		"info no access":      {Name + " info after:-900 before:0", "0x3", "403", 0},
		"history on data":     {Name + " after:-900 before:0", "0x13", "400", 0},
		"info unknown option": {Name + " info query:checkout", "0x13", "400", 0},
		"info extra command":  {Name + " info after:-900 before:0 restart", "0x13", "400", 0},
		"info missing value":  {Name + " info before:", "0x13", "400", 0},
		"info invalid time":   {Name + " info after:yesterday", "0x13", "400", 0},
		"info duplicate time": {Name + " info after:-900 after:-5", "0x13", "400", 0},
		"no sensitive access": {Name, "0x3", "403", 0},
		"invalid access":      {Name, "invalid", "403", 0},
		"start":               {"config java:collector:java:java enable", "0xffff", "404", 0},
		"restart":             {"config java:collector:java:java restart", "0xffff", "404", 0},
		"unknown argument":    {Name + " reload", "0xffff", "400", 0},
	} {
		t.Run(name, func(t *testing.T) {
			source := &fixture{}
			var out bytes.Buffer
			r := Router{Source: source, Output: netdataapi.New(&out)}
			r.Register()
			require.Contains(t, out.String(), "0x13")
			input := "FUNCTION sample 10 \"" + test.command + "\" " + test.access + " \"method=api\"\nQUIT\n"
			in, err := functions.NewInputCapsule(strings.NewReader(input))
			require.NoError(t, err)
			require.NoError(t, in.Run(context.Background(), r))
			require.Equal(t, test.reads, source.reads)
			require.Contains(t, out.String(), "FUNCTION_RESULT_BEGIN sample "+test.status+" application/json 0")
			if test.status != "200" {
				return
			}
			_, body, ok := strings.Cut(out.String(), "application/json 0\n")
			require.True(t, ok)
			var result map[string]any
			require.NoError(t, json.Unmarshal([]byte(strings.Split(body, "\n")[0]), &result))
			require.NoError(t, schema.Validate(result))
			require.Equal(t, "table", result["type"])
			require.Equal(t, float64(200), result["status"])
			require.Equal(t, float64(1), result["v"], "Cloud uses POST for v3 tables")
			require.Equal(t, float64(1), result["update_every"])
			require.Equal(t, false, result["has_history"])
			require.Equal(t, []any{}, result["accepted_params"])
			require.Equal(t, []any{}, result["required_params"])
			if test.reads == 0 {
				require.NotContains(t, result, "columns")
				require.NotContains(t, result, "data")
				return
			}
			require.Len(t, result["columns"], 9)
			want := []any{"checkout.jar", "instance", float64(12), "Collecting", "Collecting", "1 observed", "2026-01-03T00:00:00Z", true, ""}
			require.Equal(t, []any{want}, result["data"])
		})
	}
}

func TestRejectPayloadBeforeRefresh(t *testing.T) {
	source := &fixture{}
	var out bytes.Buffer
	r := Router{Source: source, Output: netdataapi.New(&out)}
	input := "FUNCTION_PAYLOAD post 10 \"java:applications\" 0x13 \"method=api\" application/json\n" +
		"{\"last\":200}\nFUNCTION_PAYLOAD_END\n" +
		"FUNCTION refresh 10 \"java:applications\" 0x13 \"method=api\"\nQUIT\n"
	in, err := functions.NewInputCapsule(strings.NewReader(input))
	require.NoError(t, err)
	require.NoError(t, in.Run(context.Background(), r))
	require.Contains(t, out.String(), "FUNCTION_RESULT_BEGIN post 400 ")
	require.Contains(t, out.String(), "FUNCTION_RESULT_BEGIN refresh 200 ")
	require.Equal(t, 1, source.reads)
}

func functionSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile("../../../../plugins.d/FUNCTION_UI_SCHEMA.json")
	require.NoError(t, err)
	var doc any
	require.NoError(t, json.Unmarshal(raw, &doc))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("schema.json", doc))
	schema, err := compiler.Compile("schema.json")
	require.NoError(t, err)
	return schema
}
