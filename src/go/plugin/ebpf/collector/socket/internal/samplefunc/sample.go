// SPDX-License-Identifier: GPL-3.0-or-later

// Package samplefunc handles restricted snapshot requests for socket event tables.
package samplefunc

import (
	"context"
	"maps"
	"net/netip"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socketwindow"
)

type snapshot[V any] interface {
	comparable
	SampleAge() (time.Duration, bool)
	SameAttachment(V) bool
}

func Handle[V snapshot[V]](
	ctx context.Context,
	req funcapi.RawMethodRequest,
	method, denied, unavailable string,
	source interface{ Load() V },
	render func(context.Context, V, time.Duration) *funcapi.FunctionResponse,
) *funcapi.FunctionResponse {
	if req.Method != method {
		return funcapi.NotFoundResponse(req.Method)
	}
	// RequireCloud enforces this mask at the Agent boundary. Direct plugin calls also need it.
	const sensitiveAccess = 0x0013
	mask, err := strconv.ParseUint(req.Permissions, 0, 64)
	if err != nil || mask&sensitiveAccess != sensitiveAccess {
		return funcapi.ErrorResponse(403, "%s", denied)
	}
	if req.Info {
		return &funcapi.FunctionResponse{}
	}
	if response := Canceled(ctx); response != nil {
		return response
	}

	view := source.Load()
	// Allow one healthy publication during rendering without following a new attachment.
	for range 2 {
		age, fresh := view.SampleAge()
		if !fresh {
			break
		}
		response := render(ctx, view, age)
		if response.RawResponse == nil {
			return response
		}
		current := source.Load()
		if errResponse := Canceled(ctx); errResponse != nil {
			return errResponse
		}
		if !view.SameAttachment(current) {
			break
		}
		if current != view {
			view = current
			continue
		}
		if _, fresh := view.SampleAge(); fresh {
			return response
		}
		break
	}
	return funcapi.UnavailableResponse(unavailable)
}

func Canceled(ctx context.Context) *funcapi.FunctionResponse {
	switch ctx.Err() {
	case context.Canceled:
		return funcapi.ErrorResponse(499, "Request cancelled.")
	case context.DeadlineExceeded:
		return funcapi.ErrorResponse(504, "Deadline exceeded.")
	}
	return nil
}

func Coverage(sample *socketwindow.Sample, age time.Duration) map[string]any {
	return map[string]any{
		"from":                sample.Time(sample.From).UnixMicro(),
		"through":             sample.Through.UnixMicro(),
		"latest_from":         sample.Time(sample.LatestFrom).UnixMicro(),
		"scan_start":          sample.Time(sample.ScanStart).UnixMicro(),
		"scan_end":            sample.Time(sample.ScanEnd).UnixMicro(),
		"age_usec":            age.Microseconds(),
		"expires":             sample.Time(sample.Expires).UnixMicro(),
		"latest_grouped":      sample.LatestGrouped,
		"latest_unattributed": sample.LatestUnattributed,
		"window_grouped":      sample.WindowGrouped,
		"window_unattributed": sample.WindowUnattributed,
		"warmup":              sample.Warmup,
		"churn":               sample.Churn,
		"cadence":             sample.Cadence,
		"detail_gap":          sample.DetailGap,
	}
}

func RangeColumns(columns map[string]any, bounds map[string]float64) map[string]any {
	// Responses may be encoded concurrently. Only range columns need a private copy.
	result := maps.Clone(columns)
	for key, upper := range bounds {
		column := maps.Clone(columns[key].(map[string]any))
		column["max"] = upper
		result[key] = column
	}
	return result
}

// Address preserves the observed family and numeric IPv6 interface scope.
func Address(address netip.Addr, scope uint32) (family, scopedAddress string) {
	family = "IPv6"
	if address.Is4() {
		family = "IPv4"
	}
	if scope != 0 {
		address = address.WithZone(strconv.FormatUint(uint64(scope), 10))
	}
	return family, address.String()
}
