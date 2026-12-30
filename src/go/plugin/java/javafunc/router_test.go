// SPDX-License-Identifier: GPL-3.0-or-later

package javafunc

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type fixture struct {
	reads  int
	charts []string
	err    error
}

func (f *fixture) Applications() ([]Application, error) {
	f.reads++
	return []Application{{
		Name:       "checkout",
		Owner:      "shop.service",
		JAR:        "checkout-1.4.jar",
		JVM:        "shop-1a2b3c4d",
		Charts:     f.charts,
		PID:        12,
		Status:     "Collecting",
		HTTP:       "Collecting",
		Pools:      "Collecting · pools: 1",
		LastSample: "2026-01-03T00:00:00Z",
	}}, f.err
}

func TestRegistration(t *testing.T) {
	methods := methods()
	require.Len(t, methods, 1)
	require.Equal(t, "java:applications", funcapi.FunctionName("java", methods[0]))
	require.True(t, methods[0].RequireCloud)
	require.True(t, methods[0].RawRequest)
	require.Equal(t, 1, methods[0].Version)
	require.Equal(t, 5, methods[0].TimeoutSeconds)
}

func TestReadOnlyProtocol(t *testing.T) {
	schema := functionSchema(t)
	for name, test := range map[string]struct {
		command, access string
		status          int
		reads           int
	}{
		"table":               {"applications", "0x13", 200, 1},
		"info":                {"applications info", "0xffff", 200, 0},
		"Cloud live info":     {"applications info after:-900 before:0", "0x13", 200, 0},
		"Cloud fixed period":  {"applications info after:1750000000 before:1750000900", "0x13", 200, 0},
		"info single bound":   {"applications info before:0", "0x13", 200, 0},
		"info no access":      {"applications info after:-900 before:0", "0x3", 403, 0},
		"history on data":     {"applications after:-900 before:0", "0x13", 400, 0},
		"info unknown option": {"applications info query:checkout", "0x13", 400, 0},
		"info extra command":  {"applications info after:-900 before:0 restart", "0x13", 400, 0},
		"info missing value":  {"applications info before:", "0x13", 400, 0},
		"info invalid time":   {"applications info after:yesterday", "0x13", 400, 0},
		"info duplicate time": {"applications info after:-900 after:-5", "0x13", 400, 0},
		"no sensitive access": {"applications", "0x3", 403, 0},
		"invalid access":      {"applications", "invalid", 403, 0},
		"start":               {"start", "0xffff", 404, 0},
		"restart":             {"restart", "0xffff", 404, 0},
		"unknown argument":    {"applications reload", "0xffff", 400, 0},
	} {
		t.Run(name, func(t *testing.T) {
			source := &fixture{}
			args := strings.Fields(test.command)
			response := newRouter(source).HandleRaw(t.Context(), funcapi.RawMethodRequest{
				Method:      args[0],
				Args:        args[1:],
				Permissions: test.access,
			})
			require.Equal(t, test.reads, source.reads)
			if test.status != 200 {
				require.Equal(t, test.status, response.Status)
				require.Nil(t, response.RawResponse)
				return
			}
			body, err := json.Marshal(response.RawResponse)
			require.NoError(t, err)
			var result map[string]any
			require.NoError(t, json.Unmarshal(body, &result))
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
				require.NotContains(t, result, "row_charts")
				require.NotContains(t, result, "data")
				return
			}
			want := map[string]any{
				"Application": "checkout", "Owner": "shop.service", "PID": float64(12), "Status": "Collecting",
				"Details": "", "HTTP": "Collecting", "Pools": "Collecting · pools: 1", "Last sample": "2026-01-03T00:00:00Z",
				"JAR file": "checkout-1.4.jar", "JVM": "shop-1a2b3c4d", "ChartContexts": nil,
			}
			require.Equal(t, []map[string]any{want}, cells(t, result))
		})
	}
}

// The dashboard finds the charts of a row with the cells that row_charts names. It offers
// none without contexts.
func TestRowCharts(t *testing.T) {
	charts := []string{"java.http_requests", "java.pool_connections"}
	response := newRouter(&fixture{charts: charts}).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method:      "applications",
		Permissions: "0x13",
	})
	body, err := json.Marshal(response.RawResponse)
	require.NoError(t, err)
	var table map[string]any
	require.NoError(t, json.Unmarshal(body, &table))
	require.NoError(t, functionSchema(t).Validate(table))
	declared := table["row_charts"].(map[string]any)
	require.Equal(t, "jvm", declared["label"])
	row := cells(t, table)[0]
	require.Equal(t, "shop-1a2b3c4d", row[declared["column"].(string)])
	require.Equal(t, []any{charts[0], charts[1]}, row[declared["contexts_column"].(string)])
	columns := table["columns"].(map[string]any)
	require.Equal(t, true, columns[declared["contexts_column"].(string)].(map[string]any)["dummy"])
}

// cells returns the rows by the names of the columns.
func cells(t *testing.T, table map[string]any) []map[string]any {
	t.Helper()
	columns := table["columns"].(map[string]any)
	var rows []map[string]any
	for _, data := range table["data"].([]any) {
		require.Len(t, data, len(columns))
		row := make(map[string]any)
		for name, column := range columns {
			row[name] = data.([]any)[int(column.(map[string]any)["index"].(float64))]
		}
		rows = append(rows, row)
	}
	return rows
}

func TestRejectPayloadBeforeRefresh(t *testing.T) {
	source := &fixture{}
	handler := newRouter(source)
	req := funcapi.RawMethodRequest{Method: "applications", Permissions: "0x0013", HasPayload: true}
	for _, body := range [][]byte{nil, []byte(`{"last":200}`)} {
		req.Payload = body
		require.Equal(t, 400, handler.HandleRaw(t.Context(), req).Status)
	}
	require.Zero(t, source.reads)

	refresh := funcapi.RawMethodRequest{Method: "applications", Permissions: "0x0013"}
	require.Equal(t, 200, handler.HandleRaw(t.Context(), refresh).RawResponse["status"])
	require.Equal(t, 1, source.reads)
}

func TestUnavailableHost(t *testing.T) {
	response := newRouter(&fixture{err: errors.New("hidden processes")}).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method:      "applications",
		Permissions: "0x13",
	})
	require.Equal(t, 503, response.Status)
	require.Contains(t, response.Message, "hidden processes")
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
