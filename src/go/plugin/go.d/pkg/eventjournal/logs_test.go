// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func testLogsConfig(dir string) LogsConfig {
	return LogsConfig{
		Dir:                dir,
		Method:             "logs",
		FunctionName:       "test:events",
		SourceSelectorName: "Event Jobs",
		SourceSelectorHelp: "Select the event jobs to query",
		DefaultFacets:      []string{"EVENT_KIND"},
		DefaultViewKeys:    []string{"MESSAGE", "EVENT_KIND"},
		DefaultHistogram:   "EVENT_KIND",
		VisibleColumns:     []string{"EVENT_KIND"},
		Subject:            "Test event",
	}
}

// writeTestStream writes one entry to the owner's stream under dir through the production writer.
func writeTestStream(t *testing.T, dir, owner, message, kind string) {
	t.Helper()
	writer := openTestWriter(t, filepath.Join(dir, owner))
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(&testEvent{
		message:  message,
		kind:     kind,
		realtime: time.Now().UnixMicro(),
	}))
	require.NoError(t, writer.Close())
}

func rawRequest(method string, info bool, payload string) funcapi.RawMethodRequest {
	return funcapi.RawMethodRequest{
		Method:  method,
		Info:    info,
		Payload: []byte(payload),
		Timeout: time.Second,
	}
}

func TestLogsConfigJournalFunction(t *testing.T) {
	cfg := testLogsConfig(t.TempDir()).JournalFunction().Config

	assert.Equal(t, "test:events", cfg.FunctionName)
	assert.Equal(t, "Event Jobs", cfg.SourceSelectorName)
	assert.Equal(t, "Select the event jobs to query", cfg.SourceSelectorHelp)
	assert.Equal(t, []string{"EVENT_KIND"}, cfg.DefaultFacets)
	assert.Equal(t, []string{"MESSAGE", "EVENT_KIND"}, cfg.DefaultViewKeys)
	assert.Equal(t, "EVENT_KIND", cfg.DefaultHistogram)
}

func TestLogsHandlerHelp(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	ctx := context.Background()

	generic := NewLogsHandler(testLogsConfig(dir)).HandleRaw(ctx, rawRequest("logs", true, ""))
	require.NotNil(t, generic.RawResponse)
	sdkHelp, _ := generic.RawResponse["help"].(string)
	assert.NotEqual(t, "Events of the test jobs", sdkHelp, "without Help the journal SDK's text stays")

	cfg := testLogsConfig(dir)
	cfg.Help = "Events of the test jobs"
	handler := NewLogsHandler(cfg)
	for name, req := range map[string]funcapi.RawMethodRequest{
		"info":  rawRequest("logs", true, ""),
		"query": rawRequest("logs", false, `{"last": 10, "direction": "backward"}`),
	} {
		resp := handler.HandleRaw(ctx, req)
		require.NotNil(t, resp.RawResponse, name)
		assert.Equal(t, "Events of the test jobs", resp.RawResponse["help"], name)
	}
}

func TestLogsHandlerQueriesOwnerStreams(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	writeTestStream(t, dir, "remote", "remote entry", "availability")
	handler := NewLogsHandler(testLogsConfig(dir))
	ctx := context.Background()

	info := handler.HandleRaw(ctx, rawRequest("logs", true, ""))
	require.NotNil(t, info.RawResponse)
	assert.Equal(t, 200, info.RawResponse["status"])
	assert.Equal(t, true, info.RawResponse["has_history"])
	assert.Equal(t, map[string]any{"name": "Event Jobs", "help": "Select the event jobs to query"},
		sourceSelector(t, info.RawResponse))
	assert.Subset(t, sourceSelectorOptionIDs(t, info.RawResponse), []string{"all", "local", "remote"})

	defaults := handler.HandleRaw(ctx, rawRequest("logs", false, `{"last": 10, "direction": "backward", "facets": []}`))
	require.NotNil(t, defaults.RawResponse)
	assert.Equal(t, 200, defaults.RawResponse["status"])
	assert.Contains(t, facetIDs(t, defaults.RawResponse), "EVENT_KIND", "an empty facets list uses the defaults")
	columns, ok := defaults.RawResponse["columns"].(map[string]any)
	require.True(t, ok)
	column, ok := columns["EVENT_KIND"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, true, column["visible"])

	all := handler.HandleRaw(ctx, rawRequest("logs", false, `{"last": 10, "direction": "backward"}`))
	require.NotNil(t, all.RawResponse)
	raw := marshal(t, all.RawResponse)
	assert.Contains(t, raw, "local entry")
	assert.Contains(t, raw, "remote entry")

	filtered := handler.HandleRaw(ctx, rawRequest("logs", false,
		`{"last": 10, "direction": "backward", "selections": {"__logs_sources": ["local"]}}`))
	require.NotNil(t, filtered.RawResponse)
	raw = marshal(t, filtered.RawResponse)
	assert.Contains(t, raw, "local entry")
	assert.NotContains(t, raw, "remote entry")
}

func TestLogsHandlerCompareColumns(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	cfg := testLogsConfig(dir)
	cfg.CompareColumns = map[string]string{
		"MESSAGE":    "EVENT_KIND",
		"MISSING":    "MESSAGE",
		"EVENT_KIND": "ABSENT",
	}
	resp := NewLogsHandler(cfg).HandleRaw(context.Background(), rawRequest("logs", false, `{"last": 10, "direction": "backward"}`))
	require.NotNil(t, resp.RawResponse)
	columns, ok := resp.RawResponse["columns"].(map[string]any)
	require.True(t, ok)

	compare := make(map[string]any)
	for key, raw := range columns {
		if value, ok := raw.(map[string]any)["compare_with"]; ok {
			compare[key] = value
		}
	}
	assert.Equal(t, map[string]any{"MESSAGE": "EVENT_KIND"}, compare, "only pairs whose columns are both present")
}

func TestLogsHandlerSQLColumns(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	cfg := testLogsConfig(dir)
	cfg.SQLColumns = []string{"MESSAGE", "ABSENT"}
	resp := NewLogsHandler(cfg).HandleRaw(context.Background(), rawRequest("logs", false, `{"last": 10, "direction": "backward"}`))
	require.NotNil(t, resp.RawResponse)
	columns, ok := resp.RawResponse["columns"].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, columns, "ABSENT")

	transforms := make(map[string]any)
	for _, key := range []string{"MESSAGE", "EVENT_KIND"} {
		column, ok := columns[key].(map[string]any)
		require.True(t, ok, key)
		options, ok := column["value_options"].(map[string]any)
		require.True(t, ok, key)
		transforms[key] = options["transform"]
	}
	assert.Equal(t, map[string]any{"MESSAGE": "sql", "EVENT_KIND": "none"}, transforms)
}

func TestLogsHandlerFieldNames(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	ctx := context.Background()
	query := `{"last": 10, "direction": "backward", "histogram": "EVENT_KIND"}`
	delta := `{"last": 10, "direction": "backward", "histogram": "EVENT_KIND", "data_only": true, "delta": true}`

	unnamed := NewLogsHandler(testLogsConfig(dir)).HandleRaw(ctx, rawRequest("logs", false, query))
	require.NotNil(t, unnamed.RawResponse)
	assert.Equal(t, true, unnamed.RawResponse["show_ids"], "without names the dashboard shows field keys")
	assert.Equal(t, "EVENT_KIND", fieldNames(t, unnamed.RawResponse)["columns"]["EVENT_KIND"])

	cfg := testLogsConfig(dir)
	cfg.FieldNames = map[string]string{"EVENT_KIND": "Event Kind", "MESSAGE": "Message", "ABSENT": "Absent"}
	handler := NewLogsHandler(cfg)

	tests := map[string]struct {
		payload   string
		want      map[string]map[string]string
		histogram string // section
	}{
		"full": {
			payload: query,
			want: map[string]map[string]string{
				"columns":              {"EVENT_KIND": "Event Kind", "MESSAGE": "Message", "timestamp": "Timestamp"},
				"facets":               {"EVENT_KIND": "Event Kind"},
				"histogram":            {"EVENT_KIND": "Event Kind"},
				"available_histograms": {"EVENT_KIND": "Event Kind"},
			},
			histogram: "histogram",
		},
		"delta": {
			payload: delta,
			want: map[string]map[string]string{
				"columns":              {"EVENT_KIND": "Event Kind", "MESSAGE": "Message", "timestamp": "Timestamp"},
				"facets_delta":         {"EVENT_KIND": "Event Kind"},
				"histogram_delta":      {"EVENT_KIND": "Event Kind"},
				"available_histograms": {"EVENT_KIND": "Event Kind"},
			},
			histogram: "histogram_delta",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			resp := handler.HandleRaw(ctx, rawRequest("logs", false, tc.payload))
			require.NotNil(t, resp.RawResponse)
			assert.Equal(t, false, resp.RawResponse["show_ids"])
			got := fieldNames(t, resp.RawResponse)
			for section, names := range tc.want {
				for key, name := range names {
					assert.Equal(t, name, got[section][key], "%s %s", section, key)
				}
			}
			for _, column := range []string{"EVENT_KIND", "MESSAGE"} {
				assert.Contains(t, got["columns"], column, "columns stay keyed by field")
			}
			histogram := resp.RawResponse[tc.histogram].(map[string]any)
			view := histogram["chart"].(map[string]any)["view"].(map[string]any)
			assert.Equal(t, "Events Distribution by Event Kind", view["title"])
		})
	}
}

func TestLogsHandlerHistogramSchema(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	handler := NewLogsHandler(testLogsConfig(dir))
	schema := timeChartSchema(t)

	tests := map[string]string{
		"events":    `{"last": 10, "direction": "backward"}`,
		"no events": `{"last": 10, "direction": "backward", "after": 1000000000, "before": 1000003600}`,
	}
	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			resp := handler.HandleRaw(context.Background(), rawRequest("logs", false, payload))
			require.NotNil(t, resp.RawResponse)
			histogram, err := jsonschema.UnmarshalJSON(strings.NewReader(marshal(t, resp.RawResponse["histogram"])))
			require.NoError(t, err)
			assert.NoError(t, schema.Validate(histogram))
		})
	}
}

// timeChartSchema compiles the definition of a chart over time from the shared Function schema.
func timeChartSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	file, err := os.Open("../../../../../plugins.d/FUNCTION_UI_SCHEMA.json")
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	document, err := jsonschema.UnmarshalJSON(file)
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("function.json", document))
	schema, err := compiler.Compile("function.json#/definitions/time_chart")
	require.NoError(t, err)
	return schema
}

func TestLogsHandlerRowLinks(t *testing.T) {
	dir := t.TempDir()
	writeTestStream(t, dir, "local", "local entry", "security")
	link := func(name, column string) funcapi.RowLink {
		return funcapi.RowLink{
			Name:       name,
			Function:   "test:details",
			Selections: []funcapi.RowLinkSelection{{Param: "kind", Column: column}},
		}
	}
	cfg := testLogsConfig(dir)
	cfg.RowLinks = []funcapi.RowLink{link("Details", "EVENT_KIND"), link("Absent", "ABSENT")}
	handler := NewLogsHandler(cfg)
	ctx := context.Background()

	tests := map[string]struct {
		req  funcapi.RawMethodRequest
		want any
	}{
		"info": {
			req: rawRequest("logs", true, ""),
		},
		"query": {
			req:  rawRequest("logs", false, `{"last": 10, "direction": "backward"}`),
			want: []funcapi.RowLink{link("Details", "EVENT_KIND")},
		},
		"delta": {
			req:  rawRequest("logs", false, `{"last": 10, "direction": "backward", "data_only": true, "delta": true}`),
			want: []funcapi.RowLink{link("Details", "EVENT_KIND")},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			resp := handler.HandleRaw(ctx, tc.req)
			require.NotNil(t, resp.RawResponse)
			assert.Equal(t, tc.want, resp.RawResponse["row_links"], "links whose columns the data response has")
		})
	}
}

// fieldNames returns the display names of a response's fields by section: the columns by their keys, the facets and
// histograms by their IDs.
func fieldNames(t *testing.T, resp map[string]any) map[string]map[string]string {
	t.Helper()
	out := make(map[string]map[string]string)
	add := func(section, key string, raw any) {
		entry, ok := raw.(map[string]any)
		require.True(t, ok, "%s %s type = %T", section, key, raw)
		if key == "" {
			key, _ = entry["id"].(string)
		}
		name, _ := entry["name"].(string)
		if out[section] == nil {
			out[section] = make(map[string]string)
		}
		out[section][key] = name
	}
	if columns, ok := resp["columns"].(map[string]any); ok {
		for key, column := range columns {
			add("columns", key, column)
		}
	}
	for _, section := range []string{"facets", "facets_delta", "available_histograms"} {
		entries, _ := resp[section].([]any)
		for _, entry := range entries {
			add(section, "", entry)
		}
	}
	for _, section := range []string{"histogram", "histogram_delta"} {
		if resp[section] != nil {
			add(section, "", resp[section])
		}
	}
	return out
}

func TestLogsHandlerErrors(t *testing.T) {
	existing := t.TempDir()
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o640))

	tests := map[string]struct {
		dir        string
		method     string
		payload    string
		wantStatus int
		wantMsg    string
	}{
		"unknown method": {
			dir:        existing,
			method:     "other",
			payload:    `{}`,
			wantStatus: 404,
		},
		"missing namespace directory": {
			dir:        filepath.Join(existing, "missing"),
			method:     "logs",
			payload:    `{}`,
			wantStatus: 503,
			wantMsg:    "Test event direct journal output has no sources",
		},
		"namespace path is a file": {
			dir:        file,
			method:     "logs",
			payload:    `{}`,
			wantStatus: 503,
			wantMsg:    "Test event direct journal output path is not a directory",
		},
		"invalid JSON": {
			dir:        existing,
			method:     "logs",
			payload:    `{`,
			wantStatus: 400,
			wantMsg:    "Test event logs query failed: unexpected end of JSON input",
		},
		"not an object": {
			dir:        existing,
			method:     "logs",
			payload:    `[]`,
			wantStatus: 400,
			wantMsg:    "Test event logs query failed: Netdata function request must be a JSON object",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			resp := NewLogsHandler(
				testLogsConfig(tc.dir),
			).HandleRaw(context.Background(), rawRequest(tc.method, false, tc.payload))
			require.NotNil(t, resp)
			assert.Equal(t, tc.wantStatus, resp.Status)
			if tc.wantMsg != "" {
				assert.Equal(t, tc.wantMsg, resp.Message)
			}
		})
	}
}

func TestSourceStateNamesSourceAfterOwner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "events")
	state := sourceState{
		root: root,
	}

	meta := state.FileMetadata(filepath.Join(root, "local", "machine", "test-events@x.journal"))
	require.NotNil(t, meta)
	assert.Equal(t, "local", meta.SourceName)

	assert.Nil(t, state.FileMetadata(root))
	assert.Nil(t, state.FileMetadata(filepath.Join(root, "..", "other", "x.journal")))
}

func sourceSelector(t *testing.T, resp map[string]any) map[string]any {
	t.Helper()
	params, ok := resp["required_params"].([]any)
	require.True(t, ok, "required_params type = %T", resp["required_params"])
	for _, paramAny := range params {
		param, ok := paramAny.(map[string]any)
		require.True(t, ok)
		if param["id"] == "__logs_sources" {
			return map[string]any{"name": param["name"], "help": param["help"]}
		}
	}
	require.Fail(t, "required_params missing __logs_sources")
	return nil
}

func sourceSelectorOptionIDs(t *testing.T, resp map[string]any) []string {
	t.Helper()
	params, ok := resp["required_params"].([]any)
	require.True(t, ok)
	var ids []string
	for _, paramAny := range params {
		param, ok := paramAny.(map[string]any)
		require.True(t, ok)
		if param["id"] != "__logs_sources" {
			continue
		}
		options, ok := param["options"].([]any)
		require.True(t, ok, "options type = %T", param["options"])
		for _, optionAny := range options {
			option, ok := optionAny.(map[string]any)
			require.True(t, ok)
			if id, ok := option["id"].(string); ok {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

func facetIDs(t *testing.T, resp map[string]any) []string {
	t.Helper()
	facets, ok := resp["facets"].([]any)
	require.True(t, ok, "facets type = %T", resp["facets"])
	var ids []string
	for _, facetAny := range facets {
		facet, ok := facetAny.(map[string]any)
		require.True(t, ok)
		if id, ok := facet["id"].(string); ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}
