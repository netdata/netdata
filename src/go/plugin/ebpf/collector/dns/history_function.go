// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const historyMethod = "query-history"
const historyFunction = "dns:" + historyMethod
const reasonIncompleteQuery = string(eventjournal.ScanIncomplete)
const historyHelp = "Search retained DNS replies and unanswered queries by observed time, client, resolver and name. DNS query history is recorded only when enabled in the DNS job."

// NewHistory creates the process-owned store shared by the DNS job and its Logs Function.
func NewHistory() *dnshistory.Store { return dnshistory.New() }

func HistoryProvider(store *dnshistory.Store) funcapi.ProcessFunctionProvider {
	return funcapi.ProcessFunctionProvider{
		ID: "dns",
		Functions: func() []funcapi.FunctionConfig {
			return []funcapi.FunctionConfig{{
				ID: historyMethod, FunctionName: historyFunction, Name: "DNS Query History", Help: historyHelp,
				UpdateEvery: 10, RequireCloud: true, Tags: "logs", ResponseType: "logs", RawRequest: true,
			}}
		},
		NewHandler: func() funcapi.MethodHandler { return newHistoryHandler(store) },
	}
}

type historyLogsHandler interface {
	funcapi.MethodHandler
	HandleRawWithFiles(context.Context, funcapi.RawMethodRequest) (*funcapi.FunctionResponse, []string)
}

type historyHandler struct {
	historyLogsHandler
	store *dnshistory.Store
}

func newHistoryHandler(store *dnshistory.Store) *historyHandler {
	columns := []string{dnshistory.FieldQueryName, dnshistory.FieldQueryType, dnshistory.FieldClient, dnshistory.FieldResolver, dnshistory.FieldOutcome, dnshistory.FieldRCode, dnshistory.FieldLatency}
	logs := eventjournal.NewLogsHandler(eventjournal.LogsConfig{
		Dir: store.Dir(), Method: historyMethod, FunctionName: historyFunction, ObservedTimePaging: true,
		Subject: "DNS query history", Help: historyHelp,
		SourceSelectorName: "DNS recorders", SourceSelectorHelp: "Select the local DNS recorder.",
		DefaultFacets:    []string{dnshistory.FieldOutcome, dnshistory.FieldRCode, dnshistory.FieldLatencyBand, dnshistory.FieldResolver, dnshistory.FieldClient, dnshistory.FieldTransport, dnshistory.FieldQueryType},
		DefaultHistogram: dnshistory.FieldOutcome,
		DefaultViewKeys:  columns,
		VisibleColumns:   columns,
		FieldNames: map[string]string{
			dnshistory.FieldQueryName: "Query name", dnshistory.FieldQueryType: "Query type", dnshistory.FieldClient: "Client", dnshistory.FieldClientPort: "Client port",
			dnshistory.FieldResolver: "Resolver", dnshistory.FieldOutcome: "Outcome", dnshistory.FieldRCode: "Response code", dnshistory.FieldLatency: "Reply latency (µs)",
			dnshistory.FieldLatencyBand: "Latency band", dnshistory.FieldAnswerCount: "Answer records", dnshistory.FieldTruncated: "Truncated",
			dnshistory.FieldTransport: "Transport", dnshistory.FieldFamily: "IP family", dnshistory.FieldStart: "Request time (Unix µs)",
		},
	})
	return &historyHandler{historyLogsHandler: logs, store: store}
}

func (h *historyHandler) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if req.Method != historyMethod {
		return funcapi.NotFoundResponse(req.Method)
	}
	// Match the Agent's signed identity, same-Space and sensitive-data ACL,
	// including when the raw handler is called directly through plugins.d.
	const sensitiveAccess = 0x0013
	mask, err := strconv.ParseUint(req.Permissions, 0, 64)
	if err != nil || mask&sensitiveAccess != sensitiveAccess {
		return funcapi.ErrorResponse(403, "Sensitive DNS history access is required.")
	}

	view := h.store.QueryView()
	if view == nil {
		// The initial writer open can sweep overlapping legacy files. Wait
		// for its inventory before accepting any page from the SDK.
		h.store.Coverage(ctx, 0, 0)
		view = h.store.QueryView()
	}
	proof := h.store.Proof()
	scan := eventjournal.ReadWithLiveMetadata(ctx, req, h.HandleRawWithFiles)
	if scan.Response.Status == 503 {
		return unavailableHistory(h.store.Coverage(ctx, 0, 0))
	}
	after, end, ok := scan.Window()
	if !ok {
		// A tail fallback can race a new append before it has a query window.
		if raw := scan.Response.RawResponse; raw["status"] == 503 {
			raw["dns_coverage"] = dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: reasonIncompleteQuery}
		}
		return scan.Response
	}
	coverage := h.store.CoverageAt(ctx, after, end, proof)
	refreshed := h.store.QueryView()
	busy := coverage.Reason == dnshistory.ReasonRecorderBusy
	if coverage.Retained == nil && !busy {
		refreshed = nil
	}
	issue := scan.Check(view, refreshed, h.store.DurableCursor(), busy)
	switch issue {
	case eventjournal.ScanUnverifiedFiles, eventjournal.ScanAmbiguousPaging, eventjournal.ScanUnconfirmedCursor:
		coverage.State = dnshistory.StateUnknown
		if issue == eventjournal.ScanAmbiguousPaging {
			coverage.Reason = string(issue)
		} else if issue == eventjournal.ScanUnverifiedFiles {
			coverage.Reason = dnshistory.ReasonStorage
		}
		return funcapi.RawResponse(map[string]any{
			"status":       503,
			"errorMessage": issue.Message(),
			"dns_coverage": coverage,
		})
	case eventjournal.ScanIncomplete:
		scan.Response.RawResponse["partial"] = true
		if coverage.State == dnshistory.StateVerified {
			coverage.State, coverage.Reason = dnshistory.StatePartial, reasonIncompleteQuery
		}
	}
	describeHistoryCoverage(scan.Response.RawResponse, coverage, scan.EmptySearch())
	return scan.Response
}

func unavailableHistory(coverage dnshistory.Coverage) *funcapi.FunctionResponse {
	if coverage.StreamAbsent {
		// With no files the SDK cannot normalize the requested time window.
		return funcapi.RawResponse(map[string]any{
			"status":       503,
			"errorMessage": "There is no retained DNS journal. Enable query_history.enabled in the DNS job to record future queries.",
			"dns_coverage": coverage,
		})
	}
	coverage = dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: dnshistory.ReasonStorage, Recording: coverage.Recording}
	return funcapi.RawResponse(map[string]any{"status": 503, "errorMessage": coverageText(coverage), "dns_coverage": coverage})
}

func describeHistoryCoverage(raw map[string]any, coverage dnshistory.Coverage, emptySearch bool) {
	// Recording evidence and retention can change without another journal row.
	raw["expires"] = 0
	raw["dns_coverage"] = coverage
	if coverage.State == dnshistory.StateVerified {
		if emptySearch && (raw["message"] == nil || raw["message"] == "OK") {
			raw["message"] = map[string]any{"title": "No matching DNS queries", "description": "The current recording covered this interval. No DNS transactions matched these filters.", "status": "info"}
		}
		return
	}

	message, _ := raw["message"].(map[string]any)
	if message == nil {
		message = map[string]any{}
		raw["message"] = message
	}
	description, _ := message["description"].(string)
	if description != "" {
		description += " "
	}
	message["description"] = description + coverageText(coverage)
	if message["title"] == nil || message["title"] == "" {
		message["title"] = "DNS recording coverage"
	}
	if message["status"] == nil || message["status"] == "" {
		message["status"] = "warning"
	}
	raw["partial"] = true
}

func coverageText(c dnshistory.Coverage) string {
	switch c.State {
	case dnshistory.StateDisabled:
		return "DNS query recording was off. Enable query_history.enabled in the DNS job to retain future observations."
	case dnshistory.StateExpired:
		return "The selected time window has expired under this node’s DNS history retention policy."
	case dnshistory.StatePartial:
		if c.Reason == reasonIncompleteQuery {
			return "The journal scan was incomplete. Repeat the query to search all retained files."
		}
		return "DNS recording was incomplete for this interval. Retained matches are shown."
	}
	if c.Reason == dnshistory.ReasonStorage {
		return "DNS query history storage is unavailable. Coverage for this time window is unknown."
	}
	return "Recording coverage for this interval is unknown. Retained matches are shown."
}
