// SPDX-License-Identifier: GPL-3.0-or-later

// Package samplefunc handles restricted snapshot requests for socket event tables.
package samplefunc

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socketwindow"
)

type snapshot[V any] interface {
	comparable
	SampleAge() (time.Duration, bool)
	SameAttachment(V) bool
}

// Source exposes only the immutable view published by the socket job.
type Source[V any] interface {
	Load() V
}

type Handler[V snapshot[V]] struct {
	Method             string
	DeniedMessage      string
	UnavailableMessage string
	UpdateEvery        int
	Source             Source[V]
	Table              func(context.Context, V, time.Duration, int) *funcapi.FunctionResponse
}

func (*Handler[V]) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (*Handler[V]) Cleanup(context.Context) {}

func (*Handler[V]) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (h *Handler[V]) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if req.Method != h.Method {
		return funcapi.NotFoundResponse(req.Method)
	}
	// RequireCloud enforces this mask at the Agent boundary. Direct plugin calls also need it.
	const sensitiveAccess = 0x0013
	mask, err := strconv.ParseUint(req.Permissions, 0, 64)
	if err != nil || mask&sensitiveAccess != sensitiveAccess {
		return funcapi.ErrorResponse(403, "%s", h.DeniedMessage)
	}
	if req.Info {
		return &funcapi.FunctionResponse{}
	}
	if response := Canceled(ctx); response != nil {
		return response
	}

	view := h.Source.Load()
	// Allow one healthy publication during rendering without following a new attachment.
	for range 2 {
		age, fresh := view.SampleAge()
		if !fresh {
			break
		}
		response := h.Table(ctx, view, age, h.UpdateEvery)
		if response.RawResponse == nil {
			return response
		}
		current := h.Source.Load()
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
	return funcapi.UnavailableResponse(h.UnavailableMessage)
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

// WriteSampleTimes displays the same monotonic sample boundaries as Coverage.
func WriteSampleTimes(message *strings.Builder, sample *socketwindow.Sample, age time.Duration) {
	const stamp = "2006-01-02T15:04:05.000000Z"
	format := func(t time.Time) string { return sample.Time(t).UTC().Format(stamp) }
	fmt.Fprintf(message, "Window %s through %s. Latest interval began %s. Scan %s to %s. Sample age %s. ",
		format(sample.From), format(sample.Through), format(sample.LatestFrom), format(sample.ScanStart), format(sample.ScanEnd),
		age.Truncate(time.Millisecond))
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
