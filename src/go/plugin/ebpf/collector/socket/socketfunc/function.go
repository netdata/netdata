// SPDX-License-Identifier: GPL-3.0-or-later

package socketfunc

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

const (
	methodID = "network-protocols"
	help     = "Linux eBPF TCP and UDP statistics (IPv4 and IPv6 combined)"
)

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:               methodID,
		FunctionName:     methodID,
		Help:             help,
		Tags:             "top",
		ResponseType:     "table",
		RequireSameSpace: true,
		TimeoutSeconds:   10,
		Version:          1,
		// The shipped Function treats info and other arguments as ordinary data calls.
		RawRequest: true,
	}}
}

type Deps interface {
	LatestSample() (delta native.Snapshot, updateEvery int, ok bool)
}

type Handler struct {
	deps Deps
}

func New(deps Deps) *Handler {
	return &Handler{
		deps: deps,
	}
}

func (*Handler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (*Handler) Handle(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.InternalErrorResponse("network-protocols requires raw request handling")
}

func (*Handler) Cleanup(context.Context) {}

func (h *Handler) HandleRaw(_ context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if req.Method != methodID {
		return funcapi.NotFoundResponse(req.Method)
	}
	delta, updateEvery, ok := h.deps.LatestSample()
	if !ok {
		return funcapi.RawResponse(map[string]any{
			"status":  503,
			"message": "network-protocols: data not yet available",
		})
	}

	expires := time.Now().Unix() + int64(updateEvery)
	result := funcapi.RawResponse(map[string]any{
		"status":              200,
		"type":                "table",
		"update_every":        updateEvery,
		"has_history":         false,
		"help":                help,
		"data":                protocolRows(delta, uint64(updateEvery)),
		"columns":             protocolColumns,
		"default_sort_column": "Received",
		"charts": map[string]funcapi.ChartConfig{
			"Traffic": {
				Name:    "Traffic",
				Type:    "stacked-bar",
				Columns: []string{"Received", "Sent"},
			},
		},
		"default_charts": funcapi.DefaultCharts{{Chart: "Traffic", GroupBy: "Transport"}}.Build(),
		"group_by": map[string]funcapi.GroupByConfig{
			"Transport": {
				Name:    "Transport",
				Columns: []string{"Transport"},
			},
		},
		"expires": expires,
	})
	result.Expiry = expires
	return result
}

func protocolRows(delta native.Snapshot, updateEvery uint64) [][]any {
	rate := func(v uint64) uint64 {
		// Round half up so small deltas (e.g. 5 calls in 10 s) remain visible.
		q, r := v/updateEvery, v%updateEvery
		if r >= (updateEvery+1)/2 {
			q++
		}
		return q
	}
	const zero uint64 = 0 // These counters are unavailable in the socket probes.
	return [][]any{
		{"TCP", "IPv4+IPv6",
			rate(delta.TCPReceived), rate(delta.TCPSent), rate(delta.TCPErrors),
			rate(delta.TCPConnectIPv4 + delta.TCPConnectIPv6), zero, rate(delta.TCPAccepted), zero,
			rate(delta.TCPReceived + delta.TCPSent + delta.TCPClose), rate(delta.TCPRetransmits), zero},
		{"UDP", "IPv4+IPv6",
			rate(delta.UDPReceived), rate(delta.UDPSent), rate(delta.UDPErrors),
			zero, zero, rate(delta.UDPAccepted), zero,
			zero, zero, zero},
	}
}

var protocolColumns = map[string]any{
	"Transport":         stringColumn(0, "Transport Protocol"),
	"Family":            stringColumn(1, "IP Protocol Family"),
	"Received":          intColumn(2, "Received (Segments/Datagrams)", "segments/datagrams/s"),
	"Sent":              intColumn(3, "Sent (Segments/Datagrams)", "segments/datagrams/s"),
	"Errors":            intColumn(4, "Errors (Failures/Rx Errors)", "errors/s"),
	"ConnActive":        intColumn(5, "Active Connections Opened", "opens/s"),
	"ConnEstablished":   intColumn(6, "Currently Established Connections", "connections"),
	"ConnPassive":       intColumn(7, "Passive Connections Opened", "opens/s"),
	"ConnReset":         intColumn(8, "Reset Connections", "resets"),
	"SegsTotal":         intColumn(9, "Total Segments", "segments/s"),
	"SegsRetransmitted": intColumn(10, "Retransmitted Segments", "segments/s"),
	"DatagramsNoPort":   intColumn(11, "Datagrams with No Port", "datagrams/s"),
}

func stringColumn(index int, name string) map[string]any {
	return funcapi.Column{
		Index:     index,
		Name:      name,
		Type:      funcapi.FieldTypeString,
		Sortable:  true,
		Sticky:    true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
		UniqueKey: true,
		Visible:   true,
	}.BuildColumn()
}

func intColumn(index int, name, units string) map[string]any {
	return funcapi.Column{
		Index:    index,
		Name:     name,
		Type:     funcapi.FieldTypeInteger,
		Units:    units,
		Sort:     funcapi.FieldSortDescending,
		Sortable: true,
		Summary:  funcapi.FieldSummarySum,
		Filter:   funcapi.FieldFilterRange,
		Visible:  true,
		ValueOptions: funcapi.ValueOptions{
			Transform: funcapi.FieldTransformNumber,
		},
	}.BuildColumn()
}
