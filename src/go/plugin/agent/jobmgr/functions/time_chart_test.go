// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"context"
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func timeChartTestChart() *funcapi.TimeChart {
	return &funcapi.TimeChart{
		ID:       "statement",
		Name:     "Statement",
		Title:    "Sessions by statement",
		Units:    "sessions",
		Start:    time.Unix(1798445400, 0),
		BarWidth: time.Minute,
		Bars:     2,
		Series: []funcapi.TimeChartSeries{
			{ID: "s1", Name: "First", Values: []float64{1.5, math.NaN()}},
			{ID: "s2", Name: "Second", Values: []float64{0, 2}},
		},
	}
}

func TestFunctionTimeChart(t *testing.T) {
	tests := map[string]struct {
		chart      func() *funcapi.TimeChart
		wantStatus int
		wantError  string
	}{
		"no chart": {
			chart:      func() *funcapi.TimeChart { return nil },
			wantStatus: 200,
		},
		"chart": {
			chart:      timeChartTestChart,
			wantStatus: 200,
		},
		"chart without series": {
			chart: func() *funcapi.TimeChart {
				chart := timeChartTestChart()
				chart.Series = nil
				return chart
			},
			wantStatus: 200,
		},
		"invalid chart": {
			chart: func() *funcapi.TimeChart {
				chart := timeChartTestChart()
				chart.Series[1].ID = "s1"
				return chart
			},
			wantStatus: 500,
			wantError:  `module returned an invalid time chart: series "s1" is repeated`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// The handler answers info with a chart too: a managed info response must leave it out.
			method := funcapi.FunctionConfig{
				ID:          "events",
				RawRequest:  true,
				ManagedInfo: true,
			}
			h := newManagedInfoHarness(t, method, "single",
				func(context.Context, string, funcapi.RawMethodRequest) *funcapi.FunctionResponse {
					resp := relationsTestResponse()
					resp.RowLinks = nil
					resp.TimeChart = tc.chart()
					return resp
				})

			info := h.call(t, []string{"info"}, nil, 200)
			assertFunctionInfoSchema(t, info, "info_response")
			assert.NotContains(t, decodeResponse(t, info), "histogram")

			data := h.call(t, nil, nil, tc.wantStatus)
			got := decodeResponse(t, data)
			if tc.wantError != "" {
				assert.Equal(t, tc.wantError, got["errorMessage"])
				return
			}
			assertFunctionInfoSchema(t, data, "data_response")
			if tc.chart() == nil {
				assert.NotContains(t, got, "histogram")
				return
			}
			want, err := json.Marshal(tc.chart())
			require.NoError(t, err)
			assert.Equal(t, decodeResponse(t, want), got["histogram"])
		})
	}
}

func TestFunctionTimeChart_RawResponse(t *testing.T) {
	method := funcapi.FunctionConfig{
		ID:             "events",
		RequiredParams: relationsTestParams(),
	}
	h := newFunctionInfoHarness(t, method, "shared", func(collectorapi.RuntimeJob) funcapi.MethodHandler {
		return &structuredInfoHandler{
			t:      t,
			params: relationsTestMethodParams,
			handle: func(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
				resp := funcapi.RawResponse(map[string]any{"status": 200, "type": "table"})
				resp.TimeChart = timeChartTestChart()
				return resp
			},
		}
	})

	got := decodeResponse(t, h.call(t, nil, nil, 200))
	assert.Equal(t, map[string]any{"status": float64(200), "type": "table"}, got)
}

func decodeResponse(t *testing.T, payload []byte) map[string]any {
	t.Helper()
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(payload, &decoded))
	return decoded
}
