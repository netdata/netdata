// SPDX-License-Identifier: GPL-3.0-or-later

package socketfunc

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/protocol"
)

const (
	methodID = "network-protocols"
	help     = "Linux TCP and UDP statistics for the monitored host network namespace (host PID 1)."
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
	LatestSample() protocol.Sample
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
	s := h.deps.LatestSample()
	if !s.Available {
		return funcapi.UnavailableResponse("network-protocols: monitored host protocol counters unavailable")
	}
	description := help
	if s.Namespace != "" {
		description += " Namespace: " + s.Namespace + "."
	}
	description += " TCP counts segments and UDP counts datagrams. Opens, endpoint states, resets and segments apply to TCP only. No-port events apply to UDP only. Blank applicable rates need two comparable counter samples."

	return &funcapi.FunctionResponse{
		Status: 200,
		Help:   description,
		Data: [][]any{
			{"TCP", s.Family, s.TCPReceived, s.TCPSent, s.TCPErrors, s.TCPActive, s.TCPEstablished, s.TCPPassive, s.TCPReset, s.TCPSegments, s.TCPRetransmitted, nil},
			{"UDP", s.Family, s.UDPReceived, s.UDPSent, s.UDPErrors, nil, nil, nil, nil, nil, nil, s.UDPNoPort},
		},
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

var protocolColumns = map[string]any{
	"Transport":         stringColumn(0, "Transport Protocol", true),
	"Family":            stringColumn(1, "IP Protocol Family", false),
	"Received":          numberColumn(2, "Received (Segments/Datagrams)", "segments/datagrams/s", funcapi.FieldTypeFloat),
	"Sent":              numberColumn(3, "Sent (Segments/Datagrams)", "segments/datagrams/s", funcapi.FieldTypeFloat),
	"Errors":            numberColumn(4, "Receive Errors", "errors/s", funcapi.FieldTypeFloat),
	"ConnActive":        numberColumn(5, "Active TCP Opens", "opens/s", funcapi.FieldTypeFloat),
	"ConnEstablished":   numberColumn(6, "TCP Endpoints in ESTABLISHED or CLOSE_WAIT", "connections", funcapi.FieldTypeInteger),
	"ConnPassive":       numberColumn(7, "Passive TCP Opens", "opens/s", funcapi.FieldTypeFloat),
	"ConnReset":         numberColumn(8, "TCP Endpoints Closing Directly from ESTABLISHED or CLOSE_WAIT", "resets/s", funcapi.FieldTypeFloat),
	"SegsTotal":         numberColumn(9, "Received + Sent TCP Segments", "segments/s", funcapi.FieldTypeFloat),
	"SegsRetransmitted": numberColumn(10, "Retransmitted Segments", "segments/s", funcapi.FieldTypeFloat),
	"DatagramsNoPort":   numberColumn(11, "Datagrams with No Port", "datagrams/s", funcapi.FieldTypeFloat),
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

func numberColumn(index int, name, units string, kind funcapi.FieldType) map[string]any {
	decimals := 0
	if kind == funcapi.FieldTypeFloat {
		decimals = 3
	}
	return funcapi.Column{
		Index:    index,
		Name:     name,
		Type:     kind,
		Units:    units,
		Sort:     funcapi.FieldSortDescending,
		Sortable: true,
		Summary:  funcapi.FieldSummaryMax,
		Filter:   funcapi.FieldFilterRange,
		Visible:  true,
		ValueOptions: funcapi.ValueOptions{
			Transform:     funcapi.FieldTransformNumber,
			DecimalPoints: decimals,
		},
	}.BuildColumn()
}
