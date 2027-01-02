// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

type c023MCPResponse struct {
	Document map[string]any
	Session  string
}

type c023MCPValidCall struct {
	label, group, expression string
	metric, dimension        string
	after, before            int64
	units                    string
	value, anomalyRate       float64
	annotations              int64
}

func c023MCPDecodeMessage(payload []byte, id int) (map[string]any, bool) {
	var doc map[string]any
	if err := json.Unmarshal(payload, &doc); err != nil {
		return nil, false
	}
	got, ok := doc["id"].(float64)
	return doc, ok && got == float64(id)
}

func c023MCPDecodeJSONResponse(t *testing.T, body []byte, id int) map[string]any {
	t.Helper()
	doc, ok := c023MCPDecodeMessage(body, id)
	if !ok {
		t.Fatalf("MCP response is not the JSON-RPC response for id %d: %q", id, body)
	}
	return doc
}

func c023MCPDecodeSSEResponse(t *testing.T, body io.Reader, id int) map[string]any {
	t.Helper()

	// A valid Streamable HTTP response may keep its SSE connection open.
	// Stop as soon as this request's response event arrives.
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 64<<10), 16<<20)
	var data []string
	decodeEvent := func() map[string]any {
		if len(data) == 0 {
			return nil
		}
		doc, ok := c023MCPDecodeMessage([]byte(strings.Join(data, "\n")), id)
		data = data[:0]
		if ok {
			return doc
		}
		return nil
	}

	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if doc := decodeEvent(); doc != nil {
				return doc
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			value := strings.TrimPrefix(line, "data:")
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
			data = append(data, value)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("MCP SSE response failed before JSON-RPC id %d arrived: %v", id, err)
	}
	if doc := decodeEvent(); doc != nil {
		return doc
	}
	t.Fatalf("MCP SSE response ended without JSON-RPC id %d", id)
	return nil
}

func c023MCPValidSessionID(session string) bool {
	if session == "" {
		return false
	}
	for _, c := range []byte(session) {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func c023MCPDo(t *testing.T, envelope map[string]any, session string) *http.Response {
	t.Helper()

	payload, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, td.BaseURL+"/mcp", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func c023MCPPost(t *testing.T, id int, method string, params map[string]any, session string) c023MCPResponse {
	t.Helper()

	resp := c023MCPDo(t, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}, session)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("MCP %s HTTP status = %d, want 200; body=%q", method, resp.StatusCode, body)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("MCP %s Content-Type is invalid: %q: %v", method, resp.Header.Get("Content-Type"), err)
	}
	var doc map[string]any
	switch mediaType {
	case "application/json":
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if len(body) == 0 {
			t.Fatalf("MCP %s returned an empty body", method)
		}
		doc = c023MCPDecodeJSONResponse(t, body, id)
	case "text/event-stream":
		doc = c023MCPDecodeSSEResponse(t, resp.Body, id)
	default:
		t.Fatalf("MCP response Content-Type = %q, want application/json or text/event-stream", mediaType)
	}
	if got := doc["jsonrpc"]; got != "2.0" {
		t.Errorf("MCP %s jsonrpc = %v, want 2.0", method, got)
	}
	if got, ok := doc["id"].(float64); !ok || got != float64(id) {
		t.Errorf("MCP %s id = %v, want %d", method, doc["id"], id)
	}

	gotSession := resp.Header.Get("Mcp-Session-Id")
	if gotSession != "" && !c023MCPValidSessionID(gotSession) {
		t.Fatalf("MCP %s returned a non-visible-ASCII Mcp-Session-Id %q", method, gotSession)
	}
	if session != "" && gotSession != "" && gotSession != session {
		t.Errorf("MCP %s changed session id from %q to %q", method, session, gotSession)
	}
	if gotSession == "" {
		gotSession = session
	}

	return c023MCPResponse{Document: doc, Session: gotSession}
}

func c023MCPNotify(t *testing.T, method string, params map[string]any, session string) {
	t.Helper()

	resp := c023MCPDo(t, map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	}, session)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted || len(body) != 0 {
		t.Fatalf("MCP notification %s returned HTTP %d body=%q, want 202 with no body",
			method, resp.StatusCode, body)
	}
}

func c023MCPResult(t *testing.T, response map[string]any, method string) map[string]any {
	t.Helper()
	if errObj, has := response["error"]; has {
		t.Fatalf("MCP %s returned an error, want success: %v", method, errObj)
	}
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("MCP %s result is missing or malformed: %v", method, response["result"])
	}
	return result
}

func c023MCPCall(t *testing.T, id int, session string, arguments map[string]any) c023MCPResponse {
	t.Helper()
	return c023MCPPost(t, id, "tools/call", map[string]any{
		"name":      "query_metrics",
		"arguments": arguments,
	}, session)
}

func c023MCPQueryDocument(t *testing.T, response map[string]any) map[string]any {
	t.Helper()

	result := c023MCPResult(t, response, "tools/call")
	content, ok := result["content"].([]any)
	if !ok || len(content) != 1 {
		t.Fatalf("MCP tools/call result.content has type %T and %d items, want exactly one text item",
			result["content"], len(content))
	}
	if raw, has := result["isError"]; has {
		isError, ok := raw.(bool)
		if !ok {
			t.Fatalf("MCP tools/call result.isError has type %T, want boolean", raw)
		}
		if isError {
			t.Fatal("MCP tools/call returned result.isError=true, want success")
		}
	}
	item, ok := content[0].(map[string]any)
	if !ok {
		t.Fatalf("MCP tools/call result.content[0] is malformed: %v", content[0])
	}
	if got := item["type"]; got != "text" {
		t.Fatalf("MCP tools/call content type = %v, want text", got)
	}
	text, ok := item["text"].(string)
	if !ok || text == "" {
		t.Fatalf("MCP tools/call content text is empty or malformed: %v", item["text"])
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("MCP query_metrics content is not JSON: %v; text=%q", err, text)
	}
	return doc
}

func c023MCPResultRow(t *testing.T, doc map[string]any) ([]any, []any) {
	t.Helper()

	result, ok := doc["result"].(map[string]any)
	if !ok {
		t.Fatalf("MCP query result is missing or malformed: %T", doc["result"])
	}

	rows, ok := result["data"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("MCP query data has type %T and %d rows, want exactly 1",
			result["data"], len(rows))
	}
	row, ok := rows[0].([]any)
	if !ok || len(row) != 2 {
		t.Fatalf("MCP query row = %v, want exactly [time point]", rows[0])
	}
	point, ok := row[1].([]any)
	if !ok || len(point) != 3 {
		t.Fatalf("MCP query point = %v, want exactly [value anomaly_rate point_annotations]", row[1])
	}
	return row, point
}

func c023MCPAssertResultSchema(t *testing.T, doc map[string]any, dimension string) {
	t.Helper()

	result, ok := doc["result"].(map[string]any)
	if !ok {
		t.Fatalf("MCP query result is missing or malformed: %T", doc["result"])
	}
	labels, ok := result["labels"].([]any)
	if !ok || len(labels) != 2 || labels[0] != "time" || labels[1] != dimension {
		t.Fatalf("MCP query labels = %v, want exactly [time %s]", result["labels"], dimension)
	}
	pointSchema, ok := result["point_schema"].(map[string]any)
	if !ok || len(pointSchema) != 3 {
		t.Fatalf("MCP query point_schema has type %T and %d fields, want exactly 3",
			result["point_schema"], len(pointSchema))
	}
	for field, wantIndex := range map[string]float64{
		"value":                    0,
		"anomaly_rate_percent":     1,
		"point_annotations_bitmap": 2,
	} {
		index, ok := pointSchema[field].(float64)
		if !ok || index != wantIndex {
			t.Errorf("MCP query point_schema.%s = %v, want exactly %.0f",
				field, pointSchema[field], wantIndex)
		}
	}
	row, point := c023MCPResultRow(t, doc)
	if _, ok := row[0].(string); !ok {
		t.Errorf("MCP query row time has type %T, want string", row[0])
	}
	for i, field := range []string{"value", "anomaly_rate_percent", "point_annotations_bitmap"} {
		if _, ok := point[i].(float64); !ok {
			t.Errorf("MCP query point %s has type %T, want number", field, point[i])
		}
	}
}

func c023MCPAssertTimestamp(t *testing.T, doc map[string]any, timestamp int64) {
	t.Helper()

	row, _ := c023MCPResultRow(t, doc)

	timeString, ok := row[0].(string)
	if !ok {
		t.Fatalf("MCP query row time has type %T, want RFC3339 string", row[0])
	}
	if _, err := time.Parse(time.RFC3339, timeString); err != nil {
		t.Fatalf("MCP query row time %q is not RFC3339: %v", timeString, err)
	}
	wantTime := time.Unix(timestamp, 0).UTC().Format(time.RFC3339)
	if timeString != wantTime {
		t.Errorf("MCP query row time = %q, want exactly %q", timeString, wantTime)
	}
}

func c023MCPAssertPointField(t *testing.T, doc map[string]any, index int, field string, want, tolerance float64) {
	t.Helper()

	_, point := c023MCPResultRow(t, doc)
	value, ok := point[index].(float64)
	if !ok {
		t.Fatalf("MCP query point %s has type %T, want number", field, point[index])
	}
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Abs(value-want) > tolerance {
		t.Errorf("MCP query point %s = %v, want exactly %v", field, value, want)
	}
}

func c023MCPAssertEcho(t *testing.T, doc map[string]any, group, expression string) {
	t.Helper()

	request := queryObject(t, doc, "request", "query request")
	aggregations := queryObject(t, request, "aggregations", "query request.aggregations")
	timeAggregation := queryObject(t, aggregations, "time", "query request.aggregations.time")
	wantGroup := group
	if group == "countif" {
		wantGroup = "percentage-of-samples"
	}
	if got := timeAggregation["time_group"]; got != wantGroup {
		t.Errorf("MCP %s canonical time_group echo = %v, want %q", group, got, wantGroup)
	}
	if got := timeAggregation["time_group_options"]; got != expression {
		t.Errorf("MCP %s time_group_options echo = %v, want %q", group, got, expression)
	}
}

func c023MCPAssertOptionsError(t *testing.T, response map[string]any, group string) {
	t.Helper()
	c023MCPAssertInvalidParams(t, response, "time_group_options for "+group)
}

// c023MCPEchoedTime reads a time of the echoed window: null is now, a string is absolute, a number is relative.
func c023MCPEchoedTime(t *testing.T, value any) int64 {
	t.Helper()

	switch echoed := value.(type) {
	case nil:
		return 0
	case string:
		at, err := time.Parse(time.RFC3339, echoed)
		if err != nil {
			t.Fatalf("MCP echoed a malformed time %q: %v", echoed, err)
		}
		return at.Unix()
	case float64:
		return int64(echoed)
	default:
		t.Fatalf("MCP echoed a time of type %T: %v", value, value)
		return 0
	}
}

// c023MCPAssertInvalidParams checks a structured -32602 INVALID_PARAMS error
// for the request described by label and returns its message.
func c023MCPAssertInvalidParams(t *testing.T, response map[string]any, label string) string {
	t.Helper()

	if result, has := response["result"]; has {
		if object, ok := result.(map[string]any); ok {
			t.Errorf("MCP accepted invalid %s: result keys=%v", label, keys(object))
		} else {
			t.Errorf("MCP accepted invalid %s: result type=%T", label, result)
		}
		return ""
	}
	errorObject, ok := response["error"].(map[string]any)
	if !ok {
		t.Errorf("MCP invalid %s returned no structured error: %v", label, response)
		return ""
	}
	if got, ok := errorObject["code"].(float64); !ok || got != -32602 {
		t.Errorf("MCP %s error.code = %v, want -32602 Invalid Params", label, errorObject["code"])
	}
	message, ok := errorObject["message"].(string)
	if !ok || message == "" {
		t.Errorf("MCP %s error.message is empty or malformed: %v", label, errorObject["message"])
	}

	data, ok := errorObject["data"].(map[string]any)
	if !ok {
		t.Errorf("MCP %s error.data is missing or malformed: %v", label, errorObject["data"])
		return message
	}
	if got := data["status"]; got != "error" {
		t.Errorf("MCP %s error.data.status = %v, want error", label, got)
	}
	if got := data["code"]; got != "INVALID_PARAMS" {
		t.Errorf("MCP %s error.data.code = %v, want INVALID_PARAMS", label, got)
	}
	if got, ok := data["codeNumeric"].(float64); !ok || got != 2 {
		t.Errorf("MCP %s error.data.codeNumeric = %v, want 2", label, data["codeNumeric"])
	}
	if got, ok := data["message"].(string); !ok || got == "" {
		t.Errorf("MCP %s error.data.message is empty or malformed: %v", label, data["message"])
	}
	return message
}

func c023MCPPushCadenceFixture(t *testing.T, host, context string) (int64, int64) {
	t.Helper()

	const (
		firstSamples  = 5
		secondSamples = 10
		secondEvery   = 10
	)
	base := int64(fixture.T0 + 1000)
	conn := connect(t, host, guid(342), stream.CapsLive)

	first := fixture.Chart{
		ID: context, Title: "MCP cadence", Units: "units", Family: "fixture",
		Context: context, UpdateEvery: 1,
		Dimensions: []fixture.Dimension{{ID: "value"}},
	}
	for i := 1; i <= firstSamples; i++ {
		first.Dimensions[0].Points = append(first.Dimensions[0].Points, fixture.Point{
			T: base + int64(i), Collected: "1", Flags: stream.FlagNotAnomalous,
		})
	}
	first.Define(conn)
	first.PushLive(conn)

	second := fixture.Chart{
		ID: context, Title: "MCP cadence", Units: "units", Family: "fixture",
		Context: context, UpdateEvery: secondEvery,
		Dimensions: []fixture.Dimension{{ID: "value"}},
	}
	transition := base + firstSamples
	for i := 1; i <= secondSamples; i++ {
		second.Dimensions[0].Points = append(second.Dimensions[0].Points, fixture.Point{
			T: transition + int64(i*secondEvery), Collected: "0", Flags: stream.FlagNotAnomalous,
		})
	}
	second.Define(conn)
	second.PushLive(conn)
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := td.WaitRetention(host, context, first.FirstT(), second.LastT(), 15*time.Second); err != nil {
		t.Fatal(err)
	}
	return base, second.LastT()
}

// c023MCPQueryMetricsProperties returns the query_metrics inputSchema properties from tools/list.
func c023MCPQueryMetricsProperties(t *testing.T, id int, session string) map[string]any {
	t.Helper()

	toolsList := c023MCPPost(t, id, "tools/list", map[string]any{}, session)
	toolsResult := c023MCPResult(t, toolsList.Document, "tools/list")
	tools, ok := toolsResult["tools"].([]any)
	if !ok || len(tools) == 0 {
		t.Fatalf("tools/list returned no tools: %v", toolsResult["tools"])
	}
	var queryMetrics map[string]any
	for _, raw := range tools {
		tool, ok := raw.(map[string]any)
		if ok && tool["name"] == "query_metrics" {
			queryMetrics = tool
			break
		}
	}
	if queryMetrics == nil {
		t.Fatal("tools/list does not expose query_metrics")
	}
	inputSchema := queryObject(t, queryMetrics, "inputSchema", "query_metrics.inputSchema")
	return queryObject(t, inputSchema, "properties", "query_metrics.inputSchema.properties")
}

// c023MCPSchemaEnum returns the enum of one query_metrics parameter, in schema order.
func c023MCPSchemaEnum(t *testing.T, properties map[string]any, parameter string) []string {
	t.Helper()

	property := queryObject(t, properties, parameter, "query_metrics.inputSchema.properties."+parameter)
	enum, ok := property["enum"].([]any)
	if !ok || len(enum) == 0 {
		t.Fatalf("query_metrics %s enum is missing or empty: %v", parameter, property["enum"])
	}
	values := make([]string, 0, len(enum))
	for _, raw := range enum {
		value, ok := raw.(string)
		if !ok || value == "" {
			t.Fatalf("query_metrics %s enum contains an empty or non-string value: %v", parameter, raw)
		}
		values = append(values, value)
	}
	return values
}

// c023MCPAssertEnumError checks that an invalid enum value is rejected with
// INVALID_PARAMS and that the message names the parameter, does not echo the
// rejected value and lists exactly the values the schema advertises for it.
func c023MCPAssertEnumError(t *testing.T, response map[string]any, parameter string, rejected any, advertised []string) {
	t.Helper()

	message := c023MCPAssertInvalidParams(t, response, parameter)
	if message == "" {
		return
	}
	if value, ok := rejected.(string); ok && value != "" && strings.Contains(message, value) {
		t.Errorf("MCP %s error message echoes the rejected value %q: %q", parameter, value, message)
	}
	if !strings.Contains(message, "'"+parameter+"'") {
		t.Errorf("MCP %s error message does not name the parameter: %q", parameter, message)
	}
	quoted := make([]string, len(advertised))
	for i, value := range advertised {
		quoted[i] = "'" + value + "'"
	}
	if want := ": " + strings.Join(quoted, ", ") + "."; !strings.HasSuffix(message, want) {
		t.Errorf("MCP %s error message does not list exactly the advertised values %v: %q",
			parameter, advertised, message)
	}
}

// c023MCPAssertMissingParam checks that a present JSON null is still reported
// like an absent required parameter (-32600).
func c023MCPAssertMissingParam(t *testing.T, response map[string]any, parameter string) {
	t.Helper()

	errorObject, ok := response["error"].(map[string]any)
	if !ok {
		t.Errorf("MCP null %s returned no structured error: %v", parameter, response)
		return
	}
	if got, ok := errorObject["code"].(float64); !ok || got != -32600 {
		t.Errorf("MCP null %s error.code = %v, want -32600", parameter, errorObject["code"])
	}
	if message, _ := errorObject["message"].(string); !strings.Contains(message, "Missing required parameter '"+parameter+"'") {
		t.Errorf("MCP null %s error.message = %q, want the missing-parameter message", parameter, message)
	}
}

func TestCase023MCPQueryMetricsContract(t *testing.T) {
	for _, contract := range []string{
		"CASE-023/mcp-protocol-lifecycle",
		"CASE-023/mcp-query-tool-schema",
		"CASE-023/mcp-valid-result-schema",
		"CASE-023/mcp-valid-query-units",
		"CASE-023/mcp-valid-query-echo",
		"CASE-023/mcp-valid-query-timestamps",
		"CASE-023/mcp-valid-query-values",
		"CASE-023/mcp-valid-query-anomaly-rates",
		"CASE-023/mcp-valid-query-annotations",
		"CASE-023/mcp-hidden-dimension-selection",
		"CASE-023/mcp-default-zero-options",
		"CASE-023/mcp-invalid-options",
		"CASE-023/mcp-invalid-numeric-options",
		"CASE-023/mcp-invalid-time-group",
		"CASE-023/mcp-time-group-null-missing",
		"CASE-023/mcp-time-group-accepted-names",
		"CASE-023/mcp-invalid-aggregation",
		"CASE-023/mcp-aggregation-null-missing",
		"CASE-023/mcp-aggregation-accepted-names",
		"CASE-023/mcp-invalid-time",
		"CASE-023/mcp-invalid-time-parameter",
		"CASE-023/mcp-invalid-time-forms",
		"CASE-023/mcp-time-accepted-forms",
	} {
		registerContract(t, contract)
	}

	const (
		host             = "c023-mcp"
		cadenceHost      = "c023-mcp-cadence"
		hiddenHost       = "c023-mcp-hidden"
		standardContext  = "fixture.c023_mcp"
		cadenceContext   = "fixture.c023_mcp_cadence"
		hiddenContext    = "fixture.c023_mcp_hidden"
		hiddenDimension  = "idle"
		visibleDimension = "busy"
	)
	standard := c023FleetFixture(standardContext)
	for i := range standard.Dimensions {
		points := standard.Dimensions[i].Points
		points[len(points)-1].Flags = stream.FlagReset
	}
	pushLiveBurst(t, host, guid(334), standard)
	if _, err := td.WaitRetention(
		host, standardContext, standard.FirstT(), standard.LastT(), 15*time.Second); err != nil {
		t.Fatal(err)
	}
	hidden := fixture.Chart{
		ID: hiddenContext, Title: "MCP hidden dimension", Units: "units", Family: "fixture",
		Context: hiddenContext, UpdateEvery: 1,
		Dimensions: []fixture.Dimension{
			{ID: visibleDimension},
			{ID: hiddenDimension, Options: "hidden"},
		},
	}
	for i := 1; i <= 12; i++ {
		ts := fixture.T0 + int64(i)
		hidden.Dimensions[0].Points = append(hidden.Dimensions[0].Points, fixture.Point{
			T: ts, Collected: strconv.Itoa(i), Flags: stream.FlagNotAnomalous,
		})
		hidden.Dimensions[1].Points = append(hidden.Dimensions[1].Points, fixture.Point{
			T: ts, Collected: strconv.Itoa(100 + i), Flags: stream.FlagNotAnomalous,
		})
	}
	pushLiveBurst(t, hiddenHost, guid(343), hidden)
	if _, err := td.WaitRetention(
		hiddenHost, hiddenContext, hidden.FirstT(), hidden.LastT(), 15*time.Second); err != nil {
		t.Fatal(err)
	}
	cadenceAfter, cadenceBefore := c023MCPPushCadenceFixture(t, cadenceHost, cadenceContext)

	groups := []struct {
		name, units string
	}{
		{name: "percentage-of-samples", units: "%"},
		{name: "countif", units: "%"},
		{name: "percentage-of-time", units: "%"},
		{name: "number-of-flaps", units: "flaps"},
		{name: "number-of-times", units: "events"},
	}

	var initialize *c023MCPResponse
	session := func(t *testing.T) c023MCPResponse {
		t.Helper()
		if initialize == nil {
			response := c023MCPPost(t, 1, "initialize", map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{},
				"clientInfo": map[string]any{
					"name":    "query-corpus",
					"version": "1",
				},
			}, "")
			c023MCPNotify(t, "notifications/initialized", map[string]any{}, response.Session)
			initialize = &response
		}
		return *initialize
	}

	t.Run("protocol-lifecycle", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-protocol-lifecycle")

		initialize := session(t)

		initializeResult := c023MCPResult(t, initialize.Document, "initialize")
		if got := initializeResult["protocolVersion"]; got != "2025-03-26" {
			t.Errorf("initialize protocolVersion = %v, want 2025-03-26", got)
		}
		serverInfo := queryObject(t, initializeResult, "serverInfo", "initialize.result.serverInfo")
		for _, key := range []string{"name", "version"} {
			if value, ok := serverInfo[key].(string); !ok || value == "" {
				t.Errorf("initialize serverInfo.%s is empty or malformed: %v", key, serverInfo[key])
			}
		}
		capabilities := queryObject(t, initializeResult, "capabilities", "initialize.result.capabilities")
		_ = queryObject(t, capabilities, "tools", "initialize.result.capabilities.tools")
	})

	t.Run("query-tool-schema", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-query-tool-schema")

		properties := c023MCPQueryMetricsProperties(t, 2, session(t).Session)
		enumSet := make(map[string]bool)
		for _, value := range c023MCPSchemaEnum(t, properties, "time_group") {
			enumSet[value] = true
		}
		for _, group := range groups {
			if !enumSet[group.name] {
				t.Errorf("query_metrics time_group enum does not contain %q", group.name)
			}
		}
		timeGroupOptions := queryObject(
			t, properties, "time_group_options",
			"query_metrics.inputSchema.properties.time_group_options",
		)
		if got := timeGroupOptions["type"]; got != "string" {
			t.Errorf("query_metrics time_group_options type = %v, want string", got)
		}
		description, ok := timeGroupOptions["description"].(string)
		if !ok || description == "" {
			t.Fatalf("query_metrics time_group_options description is empty or malformed: %v", timeGroupOptions["description"])
		}
		for _, group := range groups {
			if !strings.Contains(description, group.name) {
				t.Errorf("query_metrics time_group_options description does not name %q", group.name)
			}
		}
		for _, phrase := range []string{"omitted", "blank", "zero"} {
			if !strings.Contains(description, phrase) {
				t.Errorf("query_metrics time_group_options description does not document %q", phrase)
			}
		}
	})

	baseArguments := func(metric, dimension string, after, before int64) map[string]any {
		return map[string]any{
			"metric":            metric,
			"dimensions":        []string{dimension},
			"after":             after,
			"before":            before,
			"points":            1,
			"time_group":        "max",
			"tier":              0,
			"group_by":          []string{"dimension"},
			"aggregation":       "average",
			"cardinality_limit": 10,
			"options":           "unaligned debug",
		}
	}

	validCalls := []c023MCPValidCall{
		{
			label: "numeric", group: "percentage-of-samples", expression: "==1",
			metric: cadenceContext, dimension: "value", after: cadenceAfter, before: cadenceBefore,
			units: "%", value: 100.0 * 5.0 / 15.0,
		},
		{
			label: "numeric", group: "countif", expression: "==1",
			metric: cadenceContext, dimension: "value", after: cadenceAfter, before: cadenceBefore,
			units: "%", value: 100.0 * 5.0 / 15.0,
		},
		{
			label: "numeric", group: "percentage-of-time", expression: "==1",
			metric: cadenceContext, dimension: "value", after: cadenceAfter, before: cadenceBefore,
			units: "%", value: 100.0 * 5.0 / 105.0,
		},
		{
			label: "numeric", group: "number-of-flaps", expression: "==1",
			metric: standardContext, dimension: "bool", after: fixture.T0, before: standard.LastT(),
			units: "flaps", value: 2, anomalyRate: 100.0 / 12.0, annotations: fixture.PAReset,
		},
		{
			label: "numeric", group: "number-of-times", expression: ">20",
			metric: standardContext, dimension: "counter", after: fixture.T0, before: standard.LastT(),
			units: "events", value: 6, anomalyRate: 100.0 / 12.0, annotations: fixture.PAReset,
		},
		{
			label: "gap", group: "percentage-of-samples", expression: "==gap",
			metric: standardContext, dimension: "sparse", after: fixture.T0, before: standard.LastT(),
			units: "%", value: 100.0 * 4.0 / 12.0, anomalyRate: 12.5, annotations: fixture.PAReset,
		},
		{
			label: "gap", group: "countif", expression: "!=gap",
			metric: standardContext, dimension: "sparse", after: fixture.T0, before: standard.LastT(),
			units: "%", value: 100.0 * 8.0 / 12.0, anomalyRate: 12.5, annotations: fixture.PAReset,
		},
		{
			label: "gap", group: "percentage-of-time", expression: "==gap",
			metric: standardContext, dimension: "sparse", after: fixture.T0, before: standard.LastT(),
			units: "%", value: 100.0 * 4.0 / 12.0, anomalyRate: 12.5, annotations: fixture.PAReset,
		},
		{
			label: "gap", group: "number-of-flaps", expression: "==gap",
			metric: standardContext, dimension: "sparse", after: fixture.T0, before: standard.LastT(),
			units: "flaps", value: 1, anomalyRate: 12.5, annotations: fixture.PAReset,
		},
		{
			label: "gap", group: "number-of-times", expression: "==gap",
			metric: standardContext, dimension: "sparse", after: fixture.T0, before: standard.LastT(),
			units: "events", value: 4, anomalyRate: 12.5, annotations: fixture.PAReset,
		},
	}

	runValidCalls := func(t *testing.T, requestID int, check func(*testing.T, c023MCPValidCall, map[string]any)) {
		t.Helper()
		for _, call := range validCalls {
			call := call
			t.Run(call.group+"/"+call.label, func(t *testing.T) {
				arguments := baseArguments(call.metric, call.dimension, call.after, call.before)
				arguments["time_group"] = call.group
				arguments["time_group_options"] = call.expression
				response := c023MCPCall(t, requestID, session(t).Session, arguments)
				requestID++
				doc := c023MCPQueryDocument(t, response.Document)
				check(t, call, doc)
			})
		}
	}

	validContracts := []struct {
		name, contract string
		requestID      int
		check          func(*testing.T, c023MCPValidCall, map[string]any)
	}{
		{
			name: "valid-result-schema", contract: "CASE-023/mcp-valid-result-schema", requestID: 10,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				c023MCPAssertResultSchema(t, doc, call.dimension)
			},
		},
		{
			name: "valid-query-units", contract: "CASE-023/mcp-valid-query-units", requestID: 30,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				view := queryObject(t, doc, "view", "query view")
				if got := queryStrictOneUnit(t, view["units"], "query view.units"); got != call.units {
					t.Errorf("%s view.units = %q, want %q", call.group, got, call.units)
				}
				if got := queryStrictDimensionUnit(t, view, "query view"); got != call.units {
					t.Errorf("%s view.dimensions.units[0] = %q, want %q", call.group, got, call.units)
				}
			},
		},
		{
			name: "valid-query-echo", contract: "CASE-023/mcp-valid-query-echo", requestID: 50,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				c023MCPAssertEcho(t, doc, call.group, call.expression)
			},
		},
		{
			name: "valid-query-timestamps", contract: "CASE-023/mcp-valid-query-timestamps", requestID: 70,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				c023MCPAssertTimestamp(t, doc, call.before)
			},
		},
		{
			name: "valid-query-values", contract: "CASE-023/mcp-valid-query-values", requestID: 90,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				c023MCPAssertPointField(t, doc, 0, "value", call.value, printTol)
			},
		},
		{
			name: "valid-query-anomaly-rates", contract: "CASE-023/mcp-valid-query-anomaly-rates", requestID: 110,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				c023MCPAssertPointField(t, doc, 1, "anomaly_rate_percent", call.anomalyRate, printTol)
			},
		},
		{
			name: "valid-query-annotations", contract: "CASE-023/mcp-valid-query-annotations", requestID: 130,
			check: func(t *testing.T, call c023MCPValidCall, doc map[string]any) {
				c023MCPAssertPointField(t, doc, 2, "point_annotations_bitmap", float64(call.annotations), 0)
			},
		},
	}
	for _, contract := range validContracts {
		contract := contract
		t.Run(contract.name, func(t *testing.T) {
			trackContract(t, contract.contract)
			runValidCalls(t, contract.requestID, contract.check)
		})
	}

	t.Run("hidden-dimension-selection", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-hidden-dimension-selection")

		hiddenArguments := baseArguments(hiddenContext, hiddenDimension, fixture.T0, hidden.LastT())
		hiddenResponse := c023MCPCall(t, 160, session(t).Session, hiddenArguments)
		hiddenDoc := c023MCPQueryDocument(t, hiddenResponse.Document)
		c023MCPAssertResultSchema(t, hiddenDoc, hiddenDimension)
		c023MCPAssertTimestamp(t, hiddenDoc, hidden.LastT())
		c023MCPAssertPointField(t, hiddenDoc, 0, "value", 112, 0)

		visibleArguments := baseArguments(hiddenContext, visibleDimension, fixture.T0, hidden.LastT())
		visibleResponse := c023MCPCall(t, 161, session(t).Session, visibleArguments)
		visibleDoc := c023MCPQueryDocument(t, visibleResponse.Document)
		c023MCPAssertResultSchema(t, visibleDoc, visibleDimension)
		c023MCPAssertPointField(t, visibleDoc, 0, "value", 12, 0)
	})

	t.Run("default-zero-options", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-default-zero-options")
		requestID := 200

		for _, group := range groups {
			group := group
			dimension := "counter"
			equalZero, greaterZero := 0.0, 100.0
			switch group.name {
			case "number-of-times":
				greaterZero = 12
			case "number-of-flaps":
				dimension = "bool"
				equalZero, greaterZero = 3, 2
			}

			for _, defaultCase := range []struct {
				name        string
				value       string
				set         bool
				greaterZero bool
			}{
				{name: "missing"},
				{name: "empty", value: "", set: true},
				{name: "whitespace", value: "   ", set: true},
				{name: "operator-only", value: ">", set: true, greaterZero: true},
				{name: "operator-whitespace", value: ">   ", set: true, greaterZero: true},
			} {
				defaultCase := defaultCase
				t.Run(group.name+"/"+defaultCase.name, func(t *testing.T) {
					arguments := baseArguments(
						standardContext, dimension, fixture.T0, standard.LastT())
					arguments["time_group"] = group.name
					if defaultCase.set {
						arguments["time_group_options"] = defaultCase.value
					}
					response := c023MCPCall(t, requestID, session(t).Session, arguments)
					requestID++
					doc := c023MCPQueryDocument(t, response.Document)
					want := equalZero
					if defaultCase.greaterZero {
						want = greaterZero
					}
					c023MCPAssertPointField(t, doc, 0, "value", want, printTol)
				})
			}
		}
	})

	t.Run("invalid-options", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-invalid-options")
		requestID := 300
		for _, group := range groups {
			invalidOptions := []struct {
				name  string
				value any
			}{
				{name: "non-string", value: 0},
				{name: "null", value: nil},
				{name: "malformed", value: "abc"},
				{name: "positive-infinity", value: "+Inf"},
				{name: "negative-infinity", value: "-Inf"},
				{name: "overflow-to-infinity", value: "1e309"},
				{name: "leading-nul", value: "\x00>1"},
				{name: "interior-nul", value: ">\x001"},
				{name: "trailing-nul", value: ">1\x00"},
			}
			for _, invalid := range invalidOptions {
				t.Run(group.name+"/"+invalid.name+"-options", func(t *testing.T) {
					arguments := baseArguments(
						standardContext, "bool", fixture.T0, standard.LastT())
					arguments["time_group"] = group.name
					arguments["time_group_options"] = invalid.value
					response := c023MCPCall(t, requestID, session(t).Session, arguments)
					requestID++
					c023MCPAssertOptionsError(t, response.Document, group.name)
				})
			}
		}
	})

	t.Run("invalid-numeric-options", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-invalid-numeric-options")
		requestID := 400
		for _, group := range []string{"percentile", "trimmed-mean", "trimmed-median"} {
			for index, value := range []string{"\x0095", "9\x005", "95\x00"} {
				t.Run(group+"/nul-"+strconv.Itoa(index), func(t *testing.T) {
					arguments := baseArguments(standardContext, "bool", fixture.T0, standard.LastT())
					arguments["time_group"] = group
					arguments["time_group_options"] = value
					response := c023MCPCall(t, requestID, session(t).Session, arguments)
					requestID++
					c023MCPAssertOptionsError(t, response.Document, group)
				})
			}
		}
	})

	// Values the parsers would silently map to a default (or truncate at an
	// embedded NUL) must be rejected; known names and aliases keep working.
	invalidEnumValues := []struct {
		name  string
		value any
	}{
		{name: "unknown", value: "foo"},
		{name: "empty", value: ""},
		{name: "wrong-case", value: "MAX"},
		{name: "leading-nul", value: "\x00max"},
		{name: "interior-nul", value: "max\x00junk"},
		{name: "inside-name-nul", value: "ma\x00x"},
		{name: "trailing-nul", value: "max\x00"},
		{name: "number", value: 5},
		{name: "boolean", value: true},
		{name: "array", value: []any{"max"}},
		{name: "object", value: map[string]any{"name": "max"}},
	}

	type acceptedValue struct{ value, canonical string }
	enumParameters := []struct {
		parameter, slug string
		requestID       int
		accepted        []acceptedValue
		// echo returns the canonical name the query response reports.
		echo func(t *testing.T, request map[string]any) any
	}{
		{
			parameter: "time_group", slug: "time-group", requestID: 500,
			accepted: []acceptedValue{
				{value: "max", canonical: "max"},
				{value: "avg", canonical: "average"},
				{value: "percentile95"},
			},
			echo: func(t *testing.T, request map[string]any) any {
				aggregations := queryObject(t, request, "aggregations", "query request.aggregations")
				return queryObject(t, aggregations, "time", "query request.aggregations.time")["time_group"]
			},
		},
		{
			parameter: "aggregation", slug: "aggregation", requestID: 600,
			accepted: []acceptedValue{
				{value: "max", canonical: "max"},
				{value: "avg", canonical: "average"},
				{value: "percentage", canonical: "percentage"},
			},
			echo: func(t *testing.T, request map[string]any) any {
				aggregations := queryObject(t, request, "aggregations", "query request.aggregations")
				metrics, ok := aggregations["metrics"].([]any)
				if !ok || len(metrics) == 0 {
					t.Fatalf("query request.aggregations.metrics is missing or empty: %v", aggregations["metrics"])
				}
				pass, ok := metrics[0].(map[string]any)
				if !ok {
					t.Fatalf("query request.aggregations.metrics[0] is malformed: %v", metrics[0])
				}
				return pass["aggregation"]
			},
		},
	}

	for _, enum := range enumParameters {
		call := func(t *testing.T, id int, value any) map[string]any {
			t.Helper()
			arguments := baseArguments(standardContext, "bool", fixture.T0, standard.LastT())
			arguments[enum.parameter] = value
			return c023MCPCall(t, id, session(t).Session, arguments).Document
		}

		t.Run("invalid-"+enum.slug, func(t *testing.T) {
			trackContract(t, "CASE-023/mcp-invalid-"+enum.slug)
			advertised := c023MCPSchemaEnum(
				t, c023MCPQueryMetricsProperties(t, enum.requestID, session(t).Session), enum.parameter)
			for i, invalid := range invalidEnumValues {
				t.Run(invalid.name, func(t *testing.T) {
					response := call(t, enum.requestID+1+i, invalid.value)
					c023MCPAssertEnumError(t, response, enum.parameter, invalid.value, advertised)
				})
			}
		})

		t.Run(enum.slug+"-null-missing", func(t *testing.T) {
			trackContract(t, "CASE-023/mcp-"+enum.slug+"-null-missing")
			c023MCPAssertMissingParam(t, call(t, enum.requestID+40, nil), enum.parameter)
		})

		t.Run(enum.slug+"-accepted-names", func(t *testing.T) {
			trackContract(t, "CASE-023/mcp-"+enum.slug+"-accepted-names")
			for i, valid := range enum.accepted {
				t.Run("accepts-"+valid.value, func(t *testing.T) {
					doc := c023MCPQueryDocument(t, call(t, enum.requestID+50+i, valid.value))
					if valid.canonical == "" {
						return
					}
					request := queryObject(t, doc, "request", "query request")
					if got := enum.echo(t, request); got != valid.canonical {
						t.Errorf("MCP %s %q echo = %v, want %q", enum.parameter, valid.value, got, valid.canonical)
					}
				})
			}
		})
	}

	timeID := 700
	callWithTime := func(t *testing.T, parameter string, value any) map[string]any {
		t.Helper()
		timeID++
		arguments := baseArguments(standardContext, "bool", fixture.T0, standard.LastT())
		arguments[parameter] = value
		return c023MCPCall(t, timeID, session(t).Session, arguments).Document
	}
	validTime := time.Unix(standard.LastT(), 0).UTC().Format(time.RFC3339)
	invalidTimes := []any{
		"yesterday", "2027-01-01", "01.01.2027", "2027 01 01", "2027-01-01 10:00:00", "2026-13-45T00:00:00Z",
		"2027-02-31T00:00:00Z", "2027-02-29T00:00:00Z", "2026-04-31T00:00:00Z",
		"2027-01-01T00:00:00+00:60", "2027-01-01T00:00:00-24:00",
		".", "--", ".s", "1h - 30m", "1h .", "ago", "off", "never", "1h off", "1h Never",
		validTime + " junk", validTime + " - 1h", validTime + "\x00junk", "-60\x00", "60x", "   ",
		true, []any{}, map[string]any{},
	}
	t.Run("invalid-time", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-invalid-time")
		for _, parameter := range []string{"after", "before"} {
			for _, value := range invalidTimes {
				label := fmt.Sprintf("%s = %q", parameter, fmt.Sprint(value))
				c023MCPAssertInvalidParams(t, callWithTime(t, parameter, value), label)
			}
		}
	})
	t.Run("invalid-time-parameter", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-invalid-time-parameter")
		for _, parameter := range []string{"after", "before"} {
			message := c023MCPAssertInvalidParams(t, callWithTime(t, parameter, "yesterday"), parameter)
			if !strings.Contains(message, "parameter '"+parameter+"'") {
				t.Errorf("MCP %s error = %q, want it to name the parameter", parameter, message)
			}
		}
	})
	t.Run("invalid-time-forms", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-invalid-time-forms")
		for parameter, relativeTo := range map[string]string{"after": "'before'", "before": "now"} {
			message := c023MCPAssertInvalidParams(t, callWithTime(t, parameter, "yesterday"), parameter)
			for _, form := range []string{
				"RFC3339", "Unix epoch", "seconds relative to " + relativeTo, "duration relative to " + relativeTo,
				"empty string",
			} {
				if !strings.Contains(message, form) {
					t.Errorf("MCP %s error = %q, want it to list %s", parameter, message, form)
				}
			}
			// as 'after', "now" is an offset of zero from 'before'
			if got, want := strings.Contains(message, `"now"`), parameter == "before"; got != want {
				t.Errorf("MCP %s error = %q, lists \"now\": %t, want %t", parameter, message, got, want)
			}
		}
	})
	t.Run("accepted-time", func(t *testing.T) {
		trackContract(t, "CASE-023/mcp-time-accepted-forms")
		type acceptedTime struct {
			value any
			want  int64
		}
		leapDay := time.Date(2024, time.February, 29, 0, 0, 0, 0, time.UTC)
		for parameter, at := range map[string]int64{"after": fixture.T0, "before": standard.LastT()} {
			datetime := time.Unix(at, 0).UTC().Format(time.RFC3339)
			times := []acceptedTime{
				{datetime, at}, {datetime + " ", at}, {strconv.FormatInt(at, 10), at},
				{float64(at) + 0.25, at}, {float64(at) + 0.75, at + 1},
				{"-60", -60}, {-60.5, -61}, {"1h ago", -3600}, {"-1d12h", -129600}, {"2h-3h", -3600},
				{"1h 30m ago", -5400}, {"-.5h", -1800}, {"now", 0},
			}
			if parameter == "after" {
				times = append(times, acceptedTime{"", -3600})
			} else {
				times = append(times, acceptedTime{"", 0}, acceptedTime{"9999999999", 9999999999},
					acceptedTime{leapDay.Format(time.RFC3339), leapDay.Unix()},
					acceptedTime{"2024-02-29T23:59:00+23:59", leapDay.Unix()})
			}
			for _, accepted := range times {
				value, err := json.Marshal(accepted.value)
				if err != nil {
					t.Fatal(err)
				}
				t.Run(fmt.Sprintf("%s=%s", parameter, value), func(t *testing.T) {
					doc := c023MCPQueryDocument(t, callWithTime(t, parameter, accepted.value))
					request := queryObject(t, doc, "request", "query request")
					window := queryObject(t, request, "window", "query request window")
					if got := c023MCPEchoedTime(t, window[parameter]); got != accepted.want {
						t.Errorf("MCP %s %s = %d, want %d", parameter, value, got, accepted.want)
					}
				})
			}
		}
	})
}
