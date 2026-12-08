// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"encoding/json"
	"math"
	"strconv"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const historyMethod = "query-history"
const historyFunction = "dns:" + historyMethod
const reasonIncompleteQuery = "journal_scan_incomplete"
const reasonAmbiguousPaging = "journal_paging_ambiguous"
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
	proof := h.store.VerifiedThrough()
	response, paths := h.readHistory(ctx, req)
	if response.Status == 503 {
		// The SDK has no normalized query window when the stream is unavailable.
		return unavailableHistory(h.store.Coverage(ctx, 0, 0))
	}
	raw := response.RawResponse
	echo, ok := raw["_request"].(map[string]any)
	if !ok {
		return response
	}
	after, okAfter := echo["after_usec"].(uint64)
	before, okBefore := echo["before_usec"].(uint64)
	if !okAfter || !okBefore {
		return response
	}
	// SDK bounds include both endpoints. Coverage uses half-open intervals.
	end := min(before, uint64(math.MaxInt64-1)) + 1
	coverage := h.store.CoverageAt(ctx, int64(after), int64(end), proof)
	refreshedView := h.store.QueryView()
	if view == nil || (!view.MatchesFiles(paths) && !refreshedView.MatchesFiles(paths)) ||
		(coverage.Retained == nil && coverage.Reason != dnshistory.ReasonRecorderBusy) {
		// A scan may race rotation or find paths outside the recorder's
		// inventory. Only publish results for a validated file set.
		return funcapi.RawResponse(map[string]any{
			"status": 503, "errorMessage": "DNS history could not verify the retained journal files. Retry the query.",
			"dns_coverage": dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: dnshistory.ReasonStorage, Recording: coverage.Recording},
		})
	}
	if echo["info"] != true && coverage.Reason == dnshistory.ReasonRecorderBusy {
		// The SDK can read an append before it is durable. Even data-only
		// pages without a last_modified value can expose a new row cursor.
		stats, _ := raw["_stats"].(map[string]any)
		scan, ok := stats["sdk_explorer"].(sdkjournal.ExplorerStats)
		if !ok || scan.LastRealtimeUsec > h.store.DurableCursor() {
			return funcapi.RawResponse(map[string]any{
				"status": 503, "errorMessage": "DNS history could not confirm the journal cursor. Retry the query.",
				"dns_coverage": coverage,
			})
		}
	}
	if echo["info"] != true && (view.PagingAmbiguous(after) || refreshedView.PagingAmbiguous(after)) {
		return funcapi.RawResponse(map[string]any{
			"status":       503,
			"errorMessage": "DNS query history cannot be paged safely. The retained files may have overlapping journal times.",
			"dns_coverage": dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: reasonAmbiguousPaging, Recording: coverage.Recording},
		})
	}
	describeHistoryCoverage(raw, echo, coverage, view != refreshedView)
	return response
}

func unavailableHistory(coverage dnshistory.Coverage) *funcapi.FunctionResponse {
	if coverage.StreamAbsent {
		coverage.State, coverage.Reason = dnshistory.StateDisabled, dnshistory.ReasonDisabled
	} else {
		coverage = dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: dnshistory.ReasonStorage, Recording: coverage.Recording}
	}
	return funcapi.RawResponse(map[string]any{"status": 503, "errorMessage": coverageText(coverage), "dns_coverage": coverage})
}

func describeHistoryCoverage(raw, echo map[string]any, coverage dnshistory.Coverage, filesChanged bool) {
	files, _ := raw["_journal_files"].(map[string]any)
	skipped, _ := files["skipped"].(uint64)
	fileErrors, _ := files["errors"].([]string)
	if raw["partial"] == true || skipped > 0 || len(fileErrors) > 0 || filesChanged {
		raw["partial"] = true
		if coverage.State == dnshistory.StateVerified {
			coverage.State, coverage.Reason = dnshistory.StatePartial, reasonIncompleteQuery
		}
	}
	// Recording evidence and retention can change without another journal row.
	raw["expires"] = 0
	raw["dns_coverage"] = coverage
	if coverage.State == dnshistory.StateVerified {
		rows, hasRows := raw["data"].([]any)
		if hasRows && len(rows) == 0 && echo["info"] != true && echo["data_only"] != true && (raw["message"] == nil || raw["message"] == "OK") {
			raw["message"] = map[string]any{"title": "No matching DNS queries", "description": "The recorder covered the selected interval. No retained transactions match these filters.", "status": "info"}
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

// Checkpoints and retention can change without a new row. Bypass the SDK's
// journal-only freshness check while preserving its exclusive tail anchor.
func (h *historyHandler) readHistory(ctx context.Context, req funcapi.RawMethodRequest) (*funcapi.FunctionResponse, []string) {
	read := h.HandleRawWithFiles
	var fields map[string]any
	if req.Info || json.Unmarshal(req.Payload, &fields) != nil {
		return read(ctx, req)
	}
	since := historyQueryUint64(fields["if_modified_since"])
	if since == 0 {
		return read(ctx, req)
	}

	tail := fields["data_only"] == true && fields["tail"] == true
	if tail {
		// In the SDK a nonzero watermark selects tail paging. The first
		// microsecond of the Unix epoch predates every DNS history file.
		if historyQueryUint64(fields["anchor"]) == 0 {
			fields["anchor"] = since
		}
		fields["if_modified_since"] = 1
	} else {
		delete(fields, "if_modified_since")
	}
	req.Payload, _ = json.Marshal(fields)
	response, paths := read(ctx, req)

	if tail && response.RawResponse["status"] == uint64(304) {
		delete(fields, "if_modified_since")
		req.Payload, _ = json.Marshal(fields)
		response, paths = read(ctx, req)
		// No file matched the tail scan. If one appeared during this fallback
		// its ordinary page has different anchor semantics. Ask for a retry.
		if rows, _ := response.RawResponse["data"].([]any); len(rows) > 0 {
			return funcapi.RawResponse(map[string]any{
				"status": 503, "errorMessage": "DNS history changed during the query. Retry the selected window.",
				"dns_coverage": dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: reasonIncompleteQuery},
			}), paths
		}
	}
	if echo, ok := response.RawResponse["_request"].(map[string]any); ok {
		echo["if_modified_since"] = since
		if tail {
			preserveTail(response.RawResponse, echo, since)
		}
	}
	return response, paths
}

// The journal SDK decodes JSON numbers as float64 before converting to uint64.
func historyQueryUint64(value any) uint64 {
	if number, ok := value.(float64); ok && number >= 0 && number <= float64(math.MaxUint64) {
		return uint64(number)
	}
	return 0
}

// The dashboard continues polling after the last row it received. Without
// this watermark an idle tail replaces its accumulated rows on the next poll.
func preserveTail(raw, echo map[string]any, since uint64) {
	echo["tail"] = true
	if anchor, _ := echo["anchor"].(uint64); anchor != 0 {
		echo["direction"] = "backward"
	}
	if rows, ok := raw["data"].([]any); ok && len(rows) == 0 {
		raw["last_modified"] = since
	}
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
		return "Part of this time window lacks complete DNS evidence. Retained rows are shown. Check the recording intervals and loss counters."
	}
	if c.Reason == dnshistory.ReasonStorage {
		return "DNS query history storage is unavailable. Coverage for this time window is unknown."
	}
	return "The recorder has no durable evidence of complete capture for this time window."
}
