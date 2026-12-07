// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const historyMethod = "query-history"
const historyFunction = "dns:" + historyMethod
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

type historyHandler struct {
	*eventjournal.LogsHandler
	store *dnshistory.Store
}

func newHistoryHandler(store *dnshistory.Store) *historyHandler {
	logs := eventjournal.NewLogsHandler(eventjournal.LogsConfig{
		Dir: store.Dir(), Method: historyMethod, FunctionName: historyFunction, ObservedTimePaging: true,
		Subject: "DNS query history", Help: historyHelp,
		SourceSelectorName: "DNS recorders", SourceSelectorHelp: "Select the local DNS recorder.",
		DefaultFacets:    []string{dnshistory.FieldOutcome, dnshistory.FieldRCode, dnshistory.FieldLatencyBand, dnshistory.FieldResolver, dnshistory.FieldClient, dnshistory.FieldTransport, dnshistory.FieldQueryType},
		DefaultHistogram: dnshistory.FieldOutcome,
		DefaultViewKeys:  []string{dnshistory.FieldQueryName, dnshistory.FieldQueryType, dnshistory.FieldClient, dnshistory.FieldResolver, dnshistory.FieldOutcome, dnshistory.FieldRCode, dnshistory.FieldLatency},
		VisibleColumns:   []string{dnshistory.FieldQueryName, dnshistory.FieldQueryType, dnshistory.FieldClient, dnshistory.FieldResolver, dnshistory.FieldOutcome, dnshistory.FieldRCode, dnshistory.FieldLatency},
		FieldNames: map[string]string{
			dnshistory.FieldQueryName: "Query name", dnshistory.FieldQueryType: "Query type", dnshistory.FieldClient: "Client", dnshistory.FieldClientPort: "Client port",
			dnshistory.FieldResolver: "Resolver", dnshistory.FieldOutcome: "Outcome", dnshistory.FieldRCode: "Response code", dnshistory.FieldLatency: "Reply latency (µs)",
			dnshistory.FieldLatencyBand: "Latency band", dnshistory.FieldAnswerCount: "Answer records", dnshistory.FieldTruncated: "Truncated",
			dnshistory.FieldTransport: "Transport", dnshistory.FieldFamily: "IP family", dnshistory.FieldStart: "Request time (Unix µs)",
		},
	})
	return &historyHandler{LogsHandler: logs, store: store}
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

	proof := h.store.VerifiedThrough()
	response := h.LogsHandler.HandleRaw(ctx, req)
	raw := response.RawResponse
	if raw == nil {
		if response.Status != 503 {
			return response
		}
		// With no readable journal the SDK cannot normalize a request. Only
		// untouched, globally disabled recording is an all-time conclusion.
		coverage := h.store.Coverage(ctx, 0, math.MaxInt64)
		if !coverage.StreamAbsent || coverage.State != dnshistory.StateDisabled {
			coverage = dnshistory.Coverage{State: dnshistory.StateUnknown, Reason: dnshistory.ReasonStorage, Recording: coverage.Recording}
		}
		return funcapi.RawResponse(map[string]any{"status": 503, "errorMessage": coverageText(coverage), "dns_coverage": coverage})
	}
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
	raw["dns_coverage"] = coverage
	if rows, ok := raw["data"].([]any); coverage.State == dnshistory.StateVerified && ok && len(rows) == 0 && echo["data_only"] != true && raw["partial"] != true && raw["message"] == nil {
		raw["message"] = map[string]any{"title": "No matching DNS queries", "description": "The recorder covered the selected interval. No retained transactions match these filters.", "status": "info"}
	}
	if coverage.State != dnshistory.StateVerified {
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
	return response
}

func coverageText(c dnshistory.Coverage) string {
	switch c.State {
	case dnshistory.StateDisabled:
		return "DNS query recording was off. Enable query_history.enabled in the DNS job to retain future observations."
	case dnshistory.StateExpired:
		return "The selected time window has expired under this node’s DNS history retention policy."
	case dnshistory.StatePartial:
		return "Part of this time window lacks complete DNS evidence. Retained rows are shown. Check the recording intervals and loss counters."
	}
	if c.Reason == dnshistory.ReasonStorage {
		return "DNS query history storage is unavailable. Coverage for this time window is unknown."
	}
	return "The recorder has no durable evidence of complete capture for this time window."
}
