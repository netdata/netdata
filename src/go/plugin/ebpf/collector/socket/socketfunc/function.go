// SPDX-License-Identifier: GPL-3.0-or-later

package socketfunc

import (
	"context"
	"math"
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
		UpdateEvery:      10,
	}}
}

type Deps interface {
	LatestSample() (delta native.Snapshot, window time.Duration)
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

func (h *Handler) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != methodID {
		return funcapi.NotFoundResponse(method)
	}
	delta, window := h.deps.LatestSample()
	if window <= 0 {
		return funcapi.UnavailableResponse("network-protocols: data not yet available")
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              help,
		Data:              protocolRows(delta, window),
		Columns:           protocolColumns,
		DefaultSortColumn: "Received",
		ChartingConfig: funcapi.ChartingConfig{
			Charts: map[string]funcapi.ChartConfig{
				"Traffic": {Name: "Traffic", Type: "stacked-bar", Columns: []string{"Received", "Sent"}},
			},
			DefaultCharts: funcapi.DefaultCharts{{Chart: "Traffic", GroupBy: "Transport"}},
			GroupBy: map[string]funcapi.GroupByConfig{
				"Transport": {Name: "Transport", Columns: []string{"Transport"}},
			},
		},
	}
}

func (*Handler) Cleanup(context.Context) {}

func protocolRows(delta native.Snapshot, window time.Duration) [][]any {
	seconds := window.Seconds()
	rate := func(v uint64) float64 {
		return math.Round(float64(v) / seconds)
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
	"Transport":         stringColumn(0, "Transport Protocol", true),
	"Family":            stringColumn(1, "IP Protocol Family", false),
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

func stringColumn(index int, name string, uniqueKey bool) map[string]any {
	return funcapi.Column{
		Index:     index,
		Name:      name,
		Type:      funcapi.FieldTypeString,
		Sortable:  true,
		Sticky:    true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
		UniqueKey: uniqueKey,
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
