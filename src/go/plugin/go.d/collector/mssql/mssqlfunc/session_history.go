// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	sessionHistoryMethodID = "session-history"
	sessionHistoryHelp     = "Running requests and blockers from retained 10-second samples, including idle blockers. " +
		"Live samples have one row per request. Failed samples and gaps show when recording stopped. " +
		"SQL Server reports during gaps are best effort. Enable recording with functions.session_history.enabled. " +
		"WARNING: Query text may contain unmasked literals (potential PII)."

	// paramJournalSources is the selector of the journal SDK. A page can cover only one stream, so paramServer
	// replaces it.
	paramJournalSources = "__logs_sources"
)

func sessionHistoryFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:           sessionHistoryMethodID,
		Name:         "Session History",
		Help:         sessionHistoryHelp,
		Tags:         "logs",
		ResponseType: "logs",
	}
}

// sessionHistoryFieldNames are the names that the dashboard shows for the fields of a row.
var sessionHistoryFieldNames = map[string]string{
	sessionhistory.FieldMessage:          "Message",
	sessionhistory.FieldJob:              "Job",
	sessionhistory.FieldEvent:            "Event",
	sessionhistory.FieldSource:           "Source",
	sessionhistory.FieldSampleID:         "Sample",
	sessionhistory.FieldInterval:         "Sample Interval (ms)",
	sessionhistory.FieldServer:           "Server",
	sessionhistory.FieldServerStart:      "Server Start",
	sessionhistory.FieldServerTime:       "Server Time",
	sessionhistory.FieldBlockedSessions:  "Blocked Sessions",
	sessionhistory.FieldSession:          "Session",
	sessionhistory.FieldRequest:          "Request",
	sessionhistory.FieldLoginTime:        "Login Time",
	sessionhistory.FieldRole:             "Role",
	sessionhistory.FieldHead:             "Top of the Tree",
	sessionhistory.FieldApplication:      "Application",
	sessionhistory.FieldHost:             "Host",
	sessionhistory.FieldLogin:            "Login",
	sessionhistory.FieldClientAddress:    "Client Address",
	sessionhistory.FieldDatabase:         "Database",
	sessionhistory.FieldStatus:           "Status",
	sessionhistory.FieldCommand:          "Command",
	sessionhistory.FieldWaitType:         "Wait Type",
	sessionhistory.FieldWaitCategory:     "Wait Category",
	sessionhistory.FieldWaitTime:         "Wait Time (ms)",
	sessionhistory.FieldWaitResource:     "Wait Resource",
	sessionhistory.FieldBlockedBy:        "Blocked By",
	sessionhistory.FieldRootSession:      "Root Blocker Session",
	sessionhistory.FieldRootApplication:  "Root Blocker Application",
	sessionhistory.FieldRootHost:         "Root Blocker Host",
	sessionhistory.FieldRootLogin:        "Root Blocker Login",
	sessionhistory.FieldLongestWait:      "Longest Wait (ms)",
	sessionhistory.FieldRequestStart:     "Request Start",
	sessionhistory.FieldDuration:         "Duration (ms)",
	sessionhistory.FieldCPUTime:          "CPU Time (ms)",
	sessionhistory.FieldLogicalReads:     "Logical Reads",
	sessionhistory.FieldWrites:           "Writes",
	sessionhistory.FieldOpenTransactions: "Open Transactions",
	sessionhistory.FieldTransactionID:    "Transaction ID",
	sessionhistory.FieldTransactionStart: "Transaction Start",
	sessionhistory.FieldIsolationLevel:   "Isolation Level",
	sessionhistory.FieldQueryHash:        "Query Hash",
	sessionhistory.FieldQuery:            "Query",
	sessionhistory.FieldSessions:         "Sessions",
	sessionhistory.FieldStoredSessions:   "Stored Sessions",
	sessionhistory.FieldHeads:            "Blocking Tree Heads",
	sessionhistory.FieldThreshold:        "Blocked Process Threshold (ms)",
	sessionhistory.FieldReason:           "Reason",
	sessionhistory.FieldErrorNumber:      "SQL Server Error",
	sessionhistory.FieldGapFrom:          "Gap Start",
	sessionhistory.FieldGapTo:            "Gap End",
	sessionhistory.FieldGapServerFrom:    "Gap Start (Server Time)",
	sessionhistory.FieldGapServerTo:      "Gap End (Server Time)",
	sessionhistory.FieldGapResult:        "Gap Result",
	sessionhistory.FieldGapFilledTo:      "Gap Filled To",
	sessionhistory.FieldGapSamples:       "Samples From Reports",
	sessionhistory.FieldGapMinWait:       "Estimated Wait (ms)",
}

func sessionHistoryLogs(stream *sessionhistory.Stream) *eventjournal.LogsHandler {
	return eventjournal.NewLogsHandler(eventjournal.LogsConfig{
		Dir:                stream.Dir(),
		Method:             sessionHistoryMethodID,
		FunctionName:       "mssql:" + sessionHistoryMethodID,
		Subject:            "MSSQL session history",
		Help:               sessionHistoryHelp,
		ObservedTimePaging: true, // a stream has one writer
		DefaultFacets: []string{
			sessionhistory.FieldEvent,
			sessionhistory.FieldRole,
			sessionhistory.FieldRootApplication,
			sessionhistory.FieldRootHost,
			sessionhistory.FieldRootLogin,
			sessionhistory.FieldRootSession,
			sessionhistory.FieldApplication,
			sessionhistory.FieldHost,
			sessionhistory.FieldLogin,
			sessionhistory.FieldDatabase,
			sessionhistory.FieldWaitCategory,
			sessionhistory.FieldWaitType,
			sessionhistory.FieldSource,
		},
		DefaultHistogram: sessionhistory.FieldRole,
		DefaultViewKeys:  sessionHistoryViewKeys,
		VisibleColumns:   sessionHistoryViewKeys,
		SQLColumns:       []string{sessionhistory.FieldQuery},
		FieldNames:       sessionHistoryFieldNames,
	})
}

var sessionHistoryViewKeys = []string{
	sessionhistory.FieldMessage,
	sessionhistory.FieldRole,
	sessionhistory.FieldApplication,
	sessionhistory.FieldHost,
	sessionhistory.FieldLogin,
	sessionhistory.FieldDatabase,
	sessionhistory.FieldWaitType,
	sessionhistory.FieldQuery,
}

func (h *historyHandler) sessionHistory(
	ctx context.Context,
	req funcapi.RawMethodRequest,
) *funcapi.FunctionResponse {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	stream, selector, failed := h.selectStream(req, params)
	if failed != nil {
		return failed
	}
	logs := sessionHistoryLogs(stream)
	var response *funcapi.FunctionResponse
	if req.Info {
		response = logs.HandleRaw(ctx, req)
	} else {
		response = readSessionLogs(ctx, stream, logs, req)
	}
	raw := response.RawResponse
	if raw == nil {
		return response
	}
	if stream.ReadOnly() {
		// A terminal has no writer service to confirm a cursor. Offer a single snapshot only.
		delete(raw, "last_modified")
		raw["pagination"] = map[string]any{"enabled": false}
	}
	if accepted, ok := raw["accepted_params"].([]any); ok {
		accepted = slices.DeleteFunc(accepted, func(param any) bool { return param == paramJournalSources })
		raw["accepted_params"] = append(accepted, paramServer)
	}
	if req.Info || raw["accepted_params"] != nil {
		raw["required_params"] = []any{selector.RequiredParam()}
	}
	return response
}

// The SDK computes counts, facets, histograms and page boundaries as it reads. Limit that read to samples
// with a final marker, including when a filter hides the markers themselves.
func readSessionLogs(
	ctx context.Context,
	stream *sessionhistory.Stream,
	logs *eventjournal.LogsHandler,
	req funcapi.RawMethodRequest,
) *funcapi.FunctionResponse {
	query, err := parseSessionQuery(req.Payload)
	if err != nil {
		return funcapi.ErrorResponse(400, "%s", err)
	}
	// Use the SDK's own normalization, including relative times and sub-second boundaries.
	info := req
	query.fields["info"] = true
	info.Payload, _ = json.Marshal(query.fields)
	bounds := eventjournal.ReadWithLiveMetadata(ctx, info, logs.HandleRawWithFiles)
	after, end, ok := bounds.Window()
	if !ok {
		return bounds.Response
	}
	readOnly := stream.ReadOnly()
	var before *eventjournal.QueryView
	var cursor uint64
	if readOnly {
		if query.paging() {
			return funcapi.UnavailableResponse("Session history paging requires the running Agent.")
		}
	} else {
		inventory, err := stream.Inventory(ctx)
		if err != nil {
			return funcapi.UnavailableResponse(eventjournal.ScanUnconfirmedCursor.Message())
		}
		before = before.WithFiles(inventory.Files)
		cursor = uint64(inventory.Summary().LastJournalUsec)
	}

	from, to := time.UnixMicro(after), time.UnixMicro(end-1)
	window, err := stream.Window(ctx, from, earliest(to, time.Now()))
	if err == nil {
		err = window.CheckHeads(ctx, stream, from, nil)
	}
	if err != nil {
		return funcapi.UnavailableResponse("Could not verify session history coverage. Retry the query.")
	}
	req.Payload = query.committed(after, end-1, window.Committed)
	scan := eventjournal.ReadWithLiveMetadata(ctx, req, logs.HandleRawWithFiles)
	raw := scan.Response.RawResponse
	if raw == nil || raw["status"] != 200 {
		return scan.Response
	}
	scans := []eventjournal.LogsScan{scan}
	if field, refresh := filterSessionFacets(raw, window.Committed); refresh {
		// The SDK uses the facet vocabulary for histogram dimensions. It
		// can also advance last_modified while counting a self-filtered
		// facet. Read those two values without either affected facet.
		req.Payload = query.chartPayload(field)
		chart := eventjournal.ReadWithLiveMetadata(ctx, req, logs.HandleRawWithFiles)
		if chart.Response.RawResponse["status"] != 200 {
			return chart.Response
		}
		scans = append(scans, chart)
		for _, key := range []string{"histogram", "histogram_delta", "last_modified"} {
			if value, ok := chart.Response.RawResponse[key]; ok {
				raw[key] = value
			}
		}
	}
	var current *eventjournal.QueryView
	if !readOnly {
		inventory, err := stream.Inventory(ctx)
		if err != nil {
			return funcapi.UnavailableResponse(eventjournal.ScanUnconfirmedCursor.Message())
		}
		current = before.WithFiles(inventory.Files)
	}
	for _, read := range scans {
		if read.Incomplete() {
			return funcapi.UnavailableResponse(eventjournal.ScanIncomplete.Message())
		}
		if readOnly {
			continue
		}
		// Do not advance past an append whose marker was absent from our window.
		if issue := read.Check(before, current, cursor, true); issue != "" {
			return funcapi.UnavailableResponse(issue.Message())
		}
	}
	if echo, ok := raw["_request"].(map[string]any); ok {
		echo["selections"] = query.selections
	}
	if raw["message"] != nil && len(window.Unsampled) > 0 {
		describeUnsampled(raw, window.Unsampled)
	}
	return scan.Response
}

// The SDK pads facet options with values from the entire file. When
// several filters are present it also ignores a facet's own filter while
// counting it. Neither source proves that a sample was committed.
func filterSessionFacets(raw map[string]any, committed map[string]bool) (string, bool) {
	facets, _ := raw["facets"].([]any)
	chart, _ := raw["histogram"].(map[string]any)
	if facets == nil {
		facets, _ = raw["facets_delta"].([]any)
		chart, _ = raw["histogram_delta"].(map[string]any)
	}
	histogram, _ := chart["id"].(string)
	var refresh bool
	for _, item := range facets {
		facet := item.(map[string]any)
		key := facet["id"].(string)
		options := facet["options"].([]any)
		kept := options[:0]
		for _, entry := range options {
			option := entry.(map[string]any)
			count := option["count"].(uint64)
			id := option["id"].(string)
			if count == 0 || key == sessionhistory.FieldSampleID && !committed[id] {
				refresh = refresh || key == histogram || count > 0
				continue
			}
			option["order"] = len(kept) + 1
			kept = append(kept, option)
		}
		clear(options[len(kept):])
		facet["options"] = kept
	}
	return histogram, refresh
}

type sessionQuery struct {
	fields     map[string]any
	selections map[string]any
}

func parseSessionQuery(payload []byte) (sessionQuery, error) {
	q := sessionQuery{
		fields: make(map[string]any),
	}
	if len(bytes.TrimSpace(payload)) != 0 {
		if err := json.Unmarshal(payload, &q.fields); err != nil {
			return q, err
		}
		if q.fields == nil {
			return q, fmt.Errorf("session history request must be an object")
		}
	}
	delete(q.fields, paramServer)
	selections, ok := q.fields["selections"].(map[string]any)
	if !ok && q.fields["selections"] != nil {
		return q, fmt.Errorf("selections must be an object")
	}
	delete(selections, paramServer)
	delete(selections, paramJournalSources)
	q.selections = selections
	return q, nil
}

func (q sessionQuery) paging() bool {
	anchor, _ := q.fields["anchor"].(float64)
	since, _ := q.fields["if_modified_since"].(float64)
	return anchor > 0 || since > 0 || q.fields["tail"] == true
}

func (q sessionQuery) chartPayload(histogram string) []byte {
	// An empty list selects the defaults, which include the role histogram.
	facet := sessionhistory.FieldJob
	if histogram == facet {
		facet = sessionhistory.FieldEvent
	}
	q.fields["facets"] = []string{facet}
	if q.fields["data_only"] != true {
		q.fields["last"] = 2 // Full analysis still counts all matches.
	}
	payload, _ := json.Marshal(q.fields)
	return payload
}

func (q sessionQuery) committed(after, before int64, committed map[string]bool) []byte {
	delete(q.fields, "info")
	q.fields["after"], q.fields["before"] = after, before
	filters := make(map[string]any, len(q.selections)+1)
	maps.Copy(filters, q.selections)
	var ids []string
	if selected, ok := filters[sessionhistory.FieldSampleID].([]any); ok && len(selected) > 0 {
		for _, value := range selected {
			if id, ok := value.(string); ok && (id == sessionhistory.NoSampleID || committed[id]) {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			// An empty selection means all values to the SDK. No writer emits this ID.
			ids = []string{"!missing"}
		}
	} else {
		ids = make([]string, 0, len(committed)+1)
		ids = append(ids, sessionhistory.NoSampleID)
		for id := range committed {
			ids = append(ids, id)
		}
	}
	filters[sessionhistory.FieldSampleID] = ids
	q.fields["selections"] = filters
	payload, _ := json.Marshal(q.fields)
	return payload
}

// describeUnsampled adds the times without samples to the message of a response.
func describeUnsampled(raw map[string]any, parts []sessionhistory.Unsampled) {
	const listed = 5
	message, _ := raw["message"].(map[string]any)
	if message == nil {
		message = map[string]any{"title": "Some of this time has no samples"}
		raw["message"] = message
	}
	var texts []string
	if description, _ := message["description"].(string); description != "" {
		texts = append(texts, strings.TrimSpace(description))
	}
	const layout = "2006-01-02 15:04:05"
	for _, part := range parts[:min(len(parts), listed)] {
		prefix := "No samples"
		if part.MissingHeads {
			prefix = "Missing blockers"
		}
		texts = append(texts, fmt.Sprintf(
			"%s from %s to %s UTC. %s.", prefix,
			part.From.UTC().Format(layout),
			part.To.UTC().Format(layout),
			part.Text,
		))
	}
	if more := len(parts) - listed; more > 0 {
		texts = append(texts, fmt.Sprintf("%d more intervals with missing samples or blockers.", more))
	}
	message["description"] = strings.Join(texts, " ")
	message["status"] = "warning"
}

func earliest(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
