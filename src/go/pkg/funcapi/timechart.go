// SPDX-License-Identifier: GPL-3.0-or-later

package funcapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"
)

// TimeChart is a chart over time that a handler computed for its table: stacked bars of equal width, one after the
// other. It marshals to the chart format of log histograms.
type TimeChart struct {
	// ID and Name tell what the series are, such as the ID and the name of the selected grouping.
	ID   string
	Name string
	// Title SHOULD be the same for every timeframe: a dashboard can keep the first one it got.
	Title string
	Units string
	// Start is when the first bar starts, a whole second.
	Start time.Time
	// BarWidth is the time that each bar covers, in whole seconds.
	BarWidth time.Duration
	// Bars is the number of bars. A chart without series still covers this time.
	Bars int
	// Series are the parts of each bar, in stacking order.
	Series []TimeChartSeries
}

// TimeChartSeries is one part of the bars of a TimeChart.
type TimeChartSeries struct {
	// ID identifies the series in the chart. Two series may have the same name, but not the same ID.
	ID   string
	Name string
	// Values has one value for each bar. NaN is a bar without data, which the chart leaves empty.
	Values []float64
}

// ValidateTimeChart checks that a chart can be drawn: all texts are set, bars start and end at whole seconds, series
// IDs are unique, and every series has one value for each bar, a number or NaN.
func ValidateTimeChart(chart *TimeChart) error {
	switch {
	case chart.ID == "":
		return errors.New("requires an ID")
	case chart.Name == "":
		return errors.New("requires a name")
	case chart.Title == "":
		return errors.New("requires a title")
	case chart.Units == "":
		return errors.New("requires units")
	case chart.Start.Unix() <= 0 || chart.Start.Nanosecond() != 0:
		return fmt.Errorf("start %s is not a whole second after 1970", chart.Start)
	case chart.BarWidth <= 0 || chart.BarWidth%time.Second != 0:
		return fmt.Errorf("bar width %s is not a positive number of seconds", chart.BarWidth)
	case chart.Bars <= 0:
		return errors.New("requires at least one bar")
	}
	seen := make(map[string]struct{}, len(chart.Series))
	for i, series := range chart.Series {
		if series.ID == "" {
			return fmt.Errorf("series %d requires an ID", i)
		}
		if _, ok := seen[series.ID]; ok {
			return fmt.Errorf("series %q is repeated", series.ID)
		}
		seen[series.ID] = struct{}{}
		if series.Name == "" {
			return fmt.Errorf("series %q requires a name", series.ID)
		}
		if len(series.Values) != chart.Bars {
			return fmt.Errorf("series %q has %d values for %d bars", series.ID, len(series.Values), chart.Bars)
		}
		for bar, value := range series.Values {
			if math.IsInf(value, 0) {
				return fmt.Errorf("series %q has an infinite value in bar %d", series.ID, bar)
			}
		}
	}
	return nil
}

type (
	timeChartJSON struct {
		ID    string             `json:"id"`
		Name  string             `json:"name"`
		Chart timeChartChartJSON `json:"chart"`
	}
	timeChartChartJSON struct {
		DB     timeChartDBJSON     `json:"db"`
		View   timeChartViewJSON   `json:"view"`
		Result timeChartResultJSON `json:"result"`
	}
	timeChartDBJSON struct {
		UpdateEvery int64 `json:"update_every"`
	}
	timeChartViewJSON struct {
		Title       string                  `json:"title"`
		After       int64                   `json:"after"`
		Before      int64                   `json:"before"`
		UpdateEvery int64                   `json:"update_every"`
		Units       string                  `json:"units"`
		ChartType   string                  `json:"chart_type"`
		Dimensions  timeChartDimensionsJSON `json:"dimensions"`
	}
	timeChartDimensionsJSON struct {
		// GroupedBy has one entry, so that charts do not split series IDs at commas.
		GroupedBy  []string `json:"grouped_by"`
		IDs        []string `json:"ids"`
		Names      []string `json:"names"`
		Units      []string `json:"units"`
		Priorities []int    `json:"priorities"`
	}
	timeChartResultJSON struct {
		Labels []string           `json:"labels"`
		Point  timeChartPointJSON `json:"point"`
		// Data has one row for each bar: its start in milliseconds, then one timeChartValue for each series.
		Data [][]any `json:"data"`
	}
	// timeChartPointJSON tells the position of each part of a timeChartValue.
	timeChartPointJSON struct {
		Value       int `json:"value"`
		AnomalyRate int `json:"arp"`
		Annotations int `json:"pa"`
	}
	timeChartValue [3]any
)

// timeChartValueEmpty annotates a value without data (RRDR_VALUE_EMPTY in src/web/api/queries/rrdr.h).
const timeChartValueEmpty = 1

// MarshalJSON writes the chart as the value of the response's histogram member. The chart must be valid.
func (c TimeChart) MarshalJSON() ([]byte, error) {
	width := int64(c.BarWidth / time.Second)
	after := c.Start.Unix()

	dimensions := timeChartDimensionsJSON{
		GroupedBy:  []string{"dimension"},
		IDs:        make([]string, len(c.Series)),
		Names:      make([]string, len(c.Series)),
		Units:      make([]string, len(c.Series)),
		Priorities: make([]int, len(c.Series)),
	}
	for i, series := range c.Series {
		dimensions.IDs[i] = series.ID
		dimensions.Names[i] = series.Name
		dimensions.Units[i] = c.Units
		dimensions.Priorities[i] = i
	}

	data := make([][]any, c.Bars)
	for bar := range data {
		row := make([]any, 0, 1+len(c.Series))
		row = append(row, (after+int64(bar)*width)*1000)
		for _, series := range c.Series {
			value := timeChartValue{series.Values[bar], 0, 0}
			if math.IsNaN(series.Values[bar]) {
				value = timeChartValue{nil, 0, timeChartValueEmpty}
			}
			row = append(row, value)
		}
		data[bar] = row
	}

	return json.Marshal(timeChartJSON{
		ID:   c.ID,
		Name: c.Name,
		Chart: timeChartChartJSON{
			DB: timeChartDBJSON{
				UpdateEvery: width,
			},
			View: timeChartViewJSON{
				Title:       c.Title,
				After:       after,
				Before:      after + int64(c.Bars)*width,
				UpdateEvery: width,
				Units:       c.Units,
				ChartType:   "stackedBar",
				Dimensions:  dimensions,
			},
			Result: timeChartResultJSON{
				Labels: append([]string{"time"}, dimensions.IDs...),
				Point: timeChartPointJSON{
					Value:       0,
					AnomalyRate: 1,
					Annotations: 2,
				},
				Data: data,
			},
		},
	})
}
