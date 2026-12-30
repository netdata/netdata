// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"math"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

const (
	chartBars = 60
	// chartSeries is the number of rows with a series of their own. One more has the rest.
	chartSeries = 10
)

// timeBars divides a timeframe into bars of equal width. They start at multiples of the width, so that a bar keeps its
// time when the timeframe moves on. The first and the last one can be partly outside of the timeframe.
type timeBars struct {
	start time.Time
	width time.Duration
	count int
}

func newTimeBars(after, before time.Time) timeBars {
	bars := timeBars{
		width: max(time.Minute, (before.Sub(after) / chartBars).Round(time.Minute)),
	}
	bars.start = later(after.Truncate(bars.width), time.Unix(1, 0))
	bars.count = max(1, int((before.Sub(bars.start)+bars.width-1)/bars.width))
	return bars
}

// barTime is the part of a sample's time that falls into a bar.
type barTime struct {
	bar  int
	time time.Duration
}

func (b timeBars) split(from, to time.Time) []barTime {
	var parts []barTime
	for from.Before(to) {
		bar := int(from.Sub(b.start) / b.width)
		end := earlier(to, b.start.Add(time.Duration(bar+1)*b.width))
		parts = append(parts, barTime{
			bar:  bar,
			time: end.Sub(from),
		})
		from = end
	}
	return parts
}

// recorded returns the time of each bar that has samples.
func (b timeBars) recorded(samples []sessionhistory.SampledPart) []time.Duration {
	recorded := make([]time.Duration, b.count)
	for _, sample := range samples {
		for _, part := range b.split(sample.From, sample.To) {
			recorded[part.bar] += part.time
		}
	}
	return recorded
}

func (b timeBars) chart(id, name, title string, series []funcapi.TimeChartSeries) *funcapi.TimeChart {
	return &funcapi.TimeChart{
		ID:       id,
		Name:     name,
		Title:    title,
		Units:    "sessions",
		Start:    b.start,
		BarWidth: b.width,
		Bars:     b.count,
		Series:   series,
	}
}

// sessionTime is the time that sessions spent in what a row is about, by bar.
type sessionTime struct {
	id, name string
	byBar    []time.Duration
}

// averageSessions returns a series for each of the first rows, and one for the others together. The values are average
// numbers of sessions: their time in a bar, divided by the time of the bar that has samples. A bar without samples has
// no value.
func averageSessions(rows []sessionTime, recorded []time.Duration) []funcapi.TimeChartSeries {
	if len(rows) > chartSeries {
		rest := sessionTime{
			id:    otherRowID,
			name:  otherRowName,
			byBar: make([]time.Duration, len(recorded)),
		}
		for _, row := range rows[chartSeries:] {
			for bar, d := range row.byBar {
				rest.byBar[bar] += d
			}
		}
		rows = append(slices.Clone(rows[:chartSeries]), rest)
	}
	series := make([]funcapi.TimeChartSeries, len(rows))
	for i, row := range rows {
		values := make([]float64, len(recorded))
		for bar, d := range recorded {
			values[bar] = math.NaN()
			if d > 0 {
				values[bar] = float64(row.byBar[bar]) / float64(d)
			}
		}
		series[i] = funcapi.TimeChartSeries{
			ID:     row.id,
			Name:   row.name,
			Values: values,
		}
	}
	return series
}
