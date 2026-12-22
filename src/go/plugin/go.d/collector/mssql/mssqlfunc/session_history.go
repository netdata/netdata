// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	sessionHistoryMethodID = "session-history"
	sessionHistoryHelp     = "What the sessions of SQL Server did: running requests, blocked sessions and the sessions that block them, from the samples that a job with functions.session_history.enabled stores every 10 seconds. A session has one row in every sample that found it. The events failed and gap tell when there were no samples and why. WARNING: Query text may contain unmasked literals (potential PII)."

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
	sessionhistory.FieldGapMinWait:       "Shortest Certain Wait (ms)",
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
	if !req.Info {
		if req.Payload, err = withoutServer(req.Payload); err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
		// Without this the last sample can be missing. The job that writes the stream reports a failure.
		_ = stream.Flush(ctx)
	}

	scan := eventjournal.ReadWithLiveMetadata(ctx, req, sessionHistoryLogs(stream).HandleRawWithFiles)
	raw := scan.Response.RawResponse
	if raw == nil {
		return scan.Response
	}
	if accepted, ok := raw["accepted_params"].([]any); ok {
		accepted = slices.DeleteFunc(accepted, func(param any) bool { return param == paramJournalSources })
		raw["accepted_params"] = append(accepted, paramServer)
	}
	if req.Info || raw["accepted_params"] != nil {
		raw["required_params"] = []any{selector.RequiredParam()}
	}
	if after, end, ok := scan.Window(); ok && !req.Info && raw["message"] != nil {
		// The dashboard shows the rows of the gaps. Without them, or with a filter, only this tells what is missing.
		window, err := stream.Window(ctx, time.UnixMicro(after), earliest(time.UnixMicro(end), time.Now()))
		if err == nil && len(window.Unsampled) > 0 {
			describeUnsampled(raw, window.Unsampled)
		}
	}
	return scan.Response
}

// withoutServer removes the selection of the server, which the journal SDK would take for a filter.
func withoutServer(payload []byte) ([]byte, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return payload, nil
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	delete(request, paramServer)
	if raw, ok := request["selections"]; ok {
		var selections map[string]json.RawMessage
		if err := json.Unmarshal(raw, &selections); err != nil {
			return nil, err
		}
		delete(selections, paramServer)
		delete(selections, paramJournalSources)
		raw, err := json.Marshal(selections)
		if err != nil {
			return nil, err
		}
		request["selections"] = raw
	}
	return json.Marshal(request)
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
		texts = append(texts, fmt.Sprintf(
			"No samples from %s to %s UTC. %s.",
			part.From.UTC().Format(layout),
			part.To.UTC().Format(layout),
			part.Text,
		))
	}
	if more := len(parts) - listed; more > 0 {
		texts = append(texts, fmt.Sprintf("%d more times without samples: see the rows with the event \"gap\".", more))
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
