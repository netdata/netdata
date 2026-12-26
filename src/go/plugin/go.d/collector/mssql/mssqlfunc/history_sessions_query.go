// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

type sessionQuery struct {
	fields        map[string]any
	selections    map[string]any
	histogram     string
	separateChart bool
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

func (q *sessionQuery) selectCommitted(after, before int64, committed map[string]bool) {
	delete(q.fields, "info")
	q.fields["after"], q.fields["before"] = after, before
	q.histogram, _ = q.fields["histogram"].(string)
	// Avoid expanding thousands of internal filter values into hundreds
	// of time buckets before the SDK has applied the user's selections.
	switch q.histogram {
	case "", sessionhistory.FieldRole, sessionhistory.FieldSource, sessionhistory.FieldEvent:
		// These have a small, fixed vocabulary.
	default:
		q.separateChart = q.fields["data_only"] != true || q.fields["delta"] == true
	}
	if q.separateChart {
		q.fields["histogram"] = sessionhistory.FieldEvent
	}
	filters := make(map[string]any, len(q.selections)+1)
	maps.Copy(filters, q.selections)
	// Full SDK charts allocate a series even for selected values with no
	// matches. Bound the page chart, including the substitute event chart,
	// before its first read. Keep the original selections for the echo.
	restrictSessionValues(filters, sessionhistory.FieldRole, sessionhistory.RoleRootBlocker,
		sessionhistory.RoleBlockedBlocking, sessionhistory.RoleBlocked, sessionhistory.RoleRunning)
	restrictSessionValues(filters, sessionhistory.FieldSource, sessionhistory.SourceAgent, sessionhistory.SourceReport)
	restrictSessionValues(filters, sessionhistory.FieldEvent, sessionhistory.EventSample,
		sessionhistory.EventSession, sessionhistory.EventFailed, sessionhistory.EventGap)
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
}

func restrictSessionValues(filters map[string]any, field string, allowed ...string) {
	values, _ := filters[field].([]any)
	if len(values) == 0 {
		return
	}
	var kept []string
	var selected bool
	for _, raw := range values {
		value, ok := raw.(string)
		if !ok {
			continue // the SDK ignores non-string values
		}
		selected = true
		if slices.Contains(allowed, value) && !slices.Contains(kept, value) {
			kept = append(kept, value)
		}
	}
	if selected && len(kept) == 0 {
		// An empty selection would match every row.
		kept = []string{"!missing"}
	}
	filters[field] = kept
}

// read returns the data page first, followed by any scans used to build
// the chart. The caller verifies all of them against the same checkpoint.
func (q sessionQuery) read(
	ctx context.Context,
	req funcapi.RawMethodRequest,
	logs *eventjournal.LogsHandler,
	committed map[string]bool,
) ([]eventjournal.LogsScan, *funcapi.FunctionResponse) {
	var scans []eventjournal.LogsScan
	read := func(payload []byte) *funcapi.FunctionResponse {
		req.Payload = payload
		scan := eventjournal.ReadWithLiveMetadata(ctx, req, logs.HandleRawWithFiles)
		if scan.Response.RawResponse["status"] == 200 && scan.Incomplete() {
			// A partial count cannot bound the allocation in the next pass.
			return funcapi.UnavailableResponse(eventjournal.ScanIncomplete.Message())
		}
		scans = append(scans, scan)
		return scan.Response
	}
	payload, _ := json.Marshal(q.fields)
	page := read(payload)
	raw := page.RawResponse
	if raw["status"] != 200 {
		return nil, page
	}
	refresh := filterSessionFacets(raw, committed)
	if !q.separateChart && !refresh {
		return scans, nil
	}

	// A chart allocates one point per distinct value per time bucket.
	// Count matching values first, without constructing that matrix.
	if q.separateChart {
		counts := read(q.chartPayload(sessionhistory.FieldEvent, q.histogram))
		if counts.RawResponse["status"] != 200 {
			return nil, counts
		}
		if failure := q.checkSeries(counts.RawResponse, committed); failure != nil {
			return nil, failure
		}
	}
	chart := read(q.chartPayload(q.histogram, sessionhistory.FieldEvent))
	result := chart.RawResponse
	if result["status"] != 200 {
		return nil, chart
	}
	histogram, _ := result["histogram_delta"].(map[string]any)
	// The SDK omits empty facet values but can chart them as a series.
	graph, _ := histogram["chart"].(map[string]any)
	points, _ := graph["result"].(map[string]any)
	labels, _ := points["labels"].([]any)
	if len(labels) > sessionChartLimit+1 { // first label is time
		return nil, chartLimitError()
	}
	if _, full := raw["histogram"]; full {
		raw["histogram"] = histogram
	} else {
		raw["histogram_delta"] = histogram
		// In delta responses the SDK adds the chart to available_histograms.
		// Preserve the requested field when it was not one of the facets.
		available, _ := raw["available_histograms"].([]any)
		if q.separateChart && !slices.ContainsFunc(available, func(entry any) bool {
			return entry.(map[string]any)["id"] == q.histogram
		}) {
			raw["available_histograms"] = append(available, map[string]any{
				"id": q.histogram, "name": histogram["name"], "order": len(available) + 1,
			})
		}
	}
	// A facet pass that ignored the sample filter can advance the cursor.
	if refresh && result["last_modified"] != nil {
		raw["last_modified"] = result["last_modified"]
	}
	return scans, nil
}

// The SDK pads facet options with values from the entire file. When
// several filters are present it also ignores a facet's own filter while
// counting it. Neither source proves that a sample was committed.
func filterSessionFacets(raw map[string]any, committed map[string]bool) bool {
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
	return refresh
}

// Delta analysis uses only matching rows. Full SDK charts also include the
// file vocabulary and every selected value, even internal sample IDs. For
// a full window use a tail from the epoch so the row limit cannot stop the
// analysis, even when the caller supplied a page anchor.
func (q sessionQuery) chartPayload(histogram, facet string) []byte {
	fields := maps.Clone(q.fields)
	fields["histogram"] = histogram
	fields["facets"] = []string{facet}
	if fields["data_only"] != true {
		fields["data_only"], fields["delta"], fields["tail"] = true, true, true
		fields["anchor"], fields["if_modified_since"], fields["last"] = 1, 1, 2
	}
	payload, _ := json.Marshal(fields)
	return payload
}

func (q sessionQuery) checkSeries(raw map[string]any, committed map[string]bool) *funcapi.FunctionResponse {
	facets, _ := raw["facets_delta"].([]any)
	if len(facets) != 1 || facets[0].(map[string]any)["id"] != q.histogram {
		return funcapi.UnavailableResponse("Could not verify the histogram size. Retry the query.")
	}
	options := facets[0].(map[string]any)["options"].([]any)
	if len(options) < sessionChartLimit {
		return nil
	}
	// A facet count excludes its own filter, so intersect it with the
	// caller's selection and the mandatory marker set.
	selected := make(map[string]bool)
	if values, ok := q.selections[q.histogram].([]any); ok {
		for _, value := range values {
			if id, ok := value.(string); ok {
				selected[id] = true
			}
		}
	}
	count := 0
	var represented uint64
	for _, entry := range options {
		option := entry.(map[string]any)
		id := option["id"].(string)
		if len(selected) > 0 && !selected[id] || q.histogram == sessionhistory.FieldSampleID && !committed[id] {
			continue
		}
		rows := option["count"].(uint64)
		if rows == 0 {
			continue
		}
		represented += rows
		count++
		if count > sessionChartLimit {
			return chartLimitError()
		}
	}
	// Each row contributes one value. The SDK charts unset values as "-"
	// but omits them from the facet, so account for any remaining rows.
	items := raw["items_delta"].(map[string]any)
	if count == sessionChartLimit && items["matched"].(uint64) > represented {
		return chartLimitError()
	}
	return nil
}

func chartLimitError() *funcapi.FunctionResponse {
	return funcapi.ErrorResponse(
		400,
		"The histogram exceeds 1,000 series. Select a shorter timeframe or filter the results.",
	)
}
