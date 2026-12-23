// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"encoding/json"
	"math"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type readFiles func(context.Context, funcapi.RawMethodRequest) (*funcapi.FunctionResponse, []string)

// LogsScan pairs a Logs response with the file set actually discovered by the SDK.
type LogsScan struct {
	Response *funcapi.FunctionResponse
	paths    []string
}

// ReadWithLiveMetadata refreshes caller-supplied metadata even when the journal has no
// new entries. Callers store any metadata needed for validation before starting the scan.
func ReadWithLiveMetadata(ctx context.Context, req funcapi.RawMethodRequest, read readFiles) LogsScan {
	response, paths := readLiveMetadata(ctx, req, read)
	return LogsScan{Response: response, paths: paths}
}

// Window reports the half-open observation-time window for the normalized SDK request.
func (s LogsScan) Window() (int64, int64, bool) {
	echo, _ := s.Response.RawResponse["_request"].(map[string]any)
	after, a := echo["after_usec"].(uint64)
	before, b := echo["before_usec"].(uint64)
	if !a || !b {
		return 0, 0, false
	}
	// Even an excessively wide request must go through file and cursor
	// validation before rows can be returned. Journal timestamps fit in 55 bits.
	return int64(min(after, uint64(math.MaxInt64))), int64(min(before, uint64(math.MaxInt64-1))) + 1, true
}

// EmptySearch distinguishes a full filtered result from an empty page or tail poll.
func (s LogsScan) EmptySearch() bool {
	raw := s.Response.RawResponse
	echo, _ := raw["_request"].(map[string]any)
	anchor, _ := echo["anchor"].(uint64)
	items, _ := raw["items"].(map[string]any)
	matched, hasCount := items["matched"].(uint64)
	rows, hasRows := raw["data"].([]any)
	return echo["info"] != true && echo["data_only"] != true && echo["tail"] != true &&
		anchor == 0 && hasCount && matched == 0 && hasRows && len(rows) == 0
}

type ScanIssue string

const (
	ScanIncomplete        ScanIssue = "journal_scan_incomplete"
	ScanUnverifiedFiles   ScanIssue = "journal_files_unverified"
	ScanAmbiguousPaging   ScanIssue = "journal_paging_ambiguous"
	ScanUnconfirmedCursor ScanIssue = "journal_cursor_unconfirmed"
)

// Check validates the file set before and after the scan. If the owner could not flush
// after the read, only a scan through a previously confirmed cursor can be published.
func (s LogsScan) Check(before, after *QueryView, cursor uint64, checkCursor bool) ScanIssue {
	if before == nil || after == nil || (!before.matchesFiles(s.paths) && !after.matchesFiles(s.paths)) {
		return ScanUnverifiedFiles
	}
	raw := s.Response.RawResponse
	echo, _ := raw["_request"].(map[string]any)
	if echo["info"] != true {
		if checkCursor {
			stats, _ := raw["_stats"].(map[string]any)
			scan, ok := stats["sdk_explorer"].(sdkjournal.ExplorerStats)
			if !ok || scan.LastRealtimeUsec > cursor {
				return ScanUnconfirmedCursor
			}
		}
		start, _ := echo["after_usec"].(uint64)
		if before.pagingAmbiguous(start) || after.pagingAmbiguous(start) {
			return ScanAmbiguousPaging
		}
	}
	if s.Incomplete() || before != after {
		return ScanIncomplete
	}
	return ""
}

// Incomplete also checks for skipped files, which the SDK reports separately
// from partial results. A terminal reader can check this without a writer.
func (s LogsScan) Incomplete() bool {
	raw := s.Response.RawResponse
	files, _ := raw["_journal_files"].(map[string]any)
	skipped, _ := files["skipped"].(uint64)
	fileErrors, _ := files["errors"].([]string)
	return raw["partial"] == true || skipped > 0 || len(fileErrors) > 0
}

func (issue ScanIssue) Message() string {
	switch issue {
	case ScanUnverifiedFiles:
		return "Could not verify the retained journal files. Retry the query."
	case ScanAmbiguousPaging:
		return "The retained files may have overlapping journal times. This window cannot be paged safely."
	case ScanUnconfirmedCursor:
		return "Could not confirm the journal cursor. Retry the query."
	default:
		return "The journal scan was incomplete. Retry the query."
	}
}

// Checkpoints and retention can change without a new row. Bypass the SDK's
// journal-only freshness check while preserving its exclusive tail anchor.
func readLiveMetadata(ctx context.Context, req funcapi.RawMethodRequest, read readFiles) (*funcapi.FunctionResponse, []string) {
	var fields map[string]any
	if req.Info || json.Unmarshal(req.Payload, &fields) != nil {
		return read(ctx, req)
	}
	since := queryUint64(fields["if_modified_since"])
	if since == 0 {
		return read(ctx, req)
	}

	tail := fields["data_only"] == true && fields["tail"] == true
	if tail {
		// In the SDK a nonzero watermark selects tail paging. The first
		// microsecond of the Unix epoch predates these journal files.
		if queryUint64(fields["anchor"]) == 0 {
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
				"status": 503, "errorMessage": "The journal changed during the query. Retry the selected window.",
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
func queryUint64(value any) uint64 {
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
