// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testTimeChart() *TimeChart {
	return &TimeChart{
		ID:       "query",
		Name:     "Query",
		Title:    "Sessions by query",
		Units:    "sessions",
		Start:    time.Unix(1798445400, 0),
		BarWidth: time.Minute,
		Bars:     2,
		Series: []TimeChartSeries{
			{ID: "a", Name: "SELECT", Values: []float64{2.5, math.NaN()}},
			{ID: "a,b", Name: "SELECT", Values: []float64{0, math.NaN()}},
		},
	}
}

func TestTimeChart_MarshalJSON(t *testing.T) {
	tests := map[string]struct {
		change func(*TimeChart)
		want   string
	}{
		"two series with the same name and a bar without data": {
			change: func(*TimeChart) {},
			want: `{
				"id": "query",
				"name": "Query",
				"chart": {
					"db": {"update_every": 60},
					"view": {
						"title": "Sessions by query",
						"after": 1798445400,
						"before": 1798445520,
						"update_every": 60,
						"units": "sessions",
						"chart_type": "stackedBar",
						"dimensions": {
							"grouped_by": ["dimension"],
							"ids": ["a", "a,b"],
							"names": ["SELECT", "SELECT"],
							"units": ["sessions", "sessions"],
							"priorities": [0, 1]
						}
					},
					"result": {
						"labels": ["time", "a", "a,b"],
						"point": {"value": 0, "arp": 1, "pa": 2},
						"data": [
							[1798445400000, [2.5, 0, 0], [0, 0, 0]],
							[1798445460000, [null, 0, 1], [null, 0, 1]]
						]
					}
				}
			}`,
		},
		"no series": {
			change: func(c *TimeChart) { c.Series = nil },
			want: `{
				"id": "query",
				"name": "Query",
				"chart": {
					"db": {"update_every": 60},
					"view": {
						"title": "Sessions by query",
						"after": 1798445400,
						"before": 1798445520,
						"update_every": 60,
						"units": "sessions",
						"chart_type": "stackedBar",
						"dimensions": {
							"grouped_by": ["dimension"],
							"ids": [],
							"names": [],
							"units": [],
							"priorities": []
						}
					},
					"result": {
						"labels": ["time"],
						"point": {"value": 0, "arp": 1, "pa": 2},
						"data": [[1798445400000], [1798445460000]]
					}
				}
			}`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chart := testTimeChart()
			tc.change(chart)
			require.NoError(t, ValidateTimeChart(chart))

			got, err := json.Marshal(chart)
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

func TestValidateTimeChart(t *testing.T) {
	tests := map[string]struct {
		change  func(*TimeChart)
		wantErr string
	}{
		"no ID":               {func(c *TimeChart) { c.ID = "" }, "requires an ID"},
		"no name":             {func(c *TimeChart) { c.Name = "" }, "requires a name"},
		"no title":            {func(c *TimeChart) { c.Title = "" }, "requires a title"},
		"no units":            {func(c *TimeChart) { c.Units = "" }, "requires units"},
		"no start":            {func(c *TimeChart) { c.Start = time.Time{} }, "is not a whole second"},
		"start within second": {func(c *TimeChart) { c.Start = time.Unix(1798445400, 1) }, "is not a whole second"},
		"no bar width":        {func(c *TimeChart) { c.BarWidth = 0 }, "bar width 0s"},
		"negative bar width":  {func(c *TimeChart) { c.BarWidth = -time.Second }, "bar width -1s"},
		"bar width with a fraction of a second": {
			func(c *TimeChart) { c.BarWidth = 1500 * time.Millisecond }, "bar width 1.5s",
		},
		"no bars":          {func(c *TimeChart) { c.Bars = 0 }, "requires at least one bar"},
		"series ID empty":  {func(c *TimeChart) { c.Series[1].ID = "" }, "series 1 requires an ID"},
		"series ID twice":  {func(c *TimeChart) { c.Series[1].ID = "a" }, `series "a" is repeated`},
		"series name":      {func(c *TimeChart) { c.Series[0].Name = "" }, `series "a" requires a name`},
		"value missing":    {func(c *TimeChart) { c.Series[0].Values = []float64{1} }, "1 values for 2 bars"},
		"one value extra":  {func(c *TimeChart) { c.Bars = 1 }, "2 values for 1 bars"},
		"infinite value":   {func(c *TimeChart) { c.Series[1].Values[1] = math.Inf(1) }, "infinite value in bar 1"},
		"-infinite value":  {func(c *TimeChart) { c.Series[1].Values[0] = math.Inf(-1) }, "infinite value in bar 0"},
		"negative, finite": {func(c *TimeChart) { c.Series[0].Values[0] = -1 }, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			chart := testTimeChart()
			tc.change(chart)

			err := ValidateTimeChart(chart)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}
