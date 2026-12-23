// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_SourceLifecycle(t *testing.T) {
	both := statusPage(t, sourceStats{Name: "news", Listeners: 2}, sourceStats{Name: "news_fm", Listeners: 5})
	c, srv := newTestCollector(t, both)
	charts := newSourceCharts(t, c)
	assert.Equal(t, map[string]int64{"news": 2, "news_fm": 5}, charts.collect())

	// A failed collection forgets no source.
	srv.page = readFile(t, "testdata/stats_no_sources.json")
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Len(t, c.sources, 2)

	// The name of the source that is gone is a prefix of the other name.
	srv.page = statusPage(t, sourceStats{Name: "news_fm", Listeners: 3})
	assert.Equal(t, map[string]int64{"news_fm": 3}, charts.collect())

	srv.page = both
	assert.Equal(t, map[string]int64{"news": 2, "news_fm": 5}, charts.collect())

	// Icecast can report mount points without a name only.
	srv.page = statusPage(t, sourceStats{Listeners: 4})
	assert.Empty(t, charts.collect())
	assert.Empty(t, c.sources)
}

// The names of each case give one published chart ID, and the first source has the chart.
func TestCollector_SourcesWithOneChartID(t *testing.T) {
	tests := map[string]struct {
		first string
		other string
	}{
		"dot":                 {first: "radio.one", other: "radio_one"},
		"space":               {first: "radio one", other: "radio_one"},
		"backslash":           {first: `Rock\FM`, other: "Rock_FM"},
		"apostrophe":          {first: "Rock'FM", other: "RockFM"},
		"only whitespace":     {first: "\u00a0", other: "\u2003"},
		"trailing whitespace": {first: "Rock", other: "Rock\u00a0"},
		"line breaks":         {first: "Rock\rFM", other: "Rock\nFM"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			first := sourceStats{Name: sourceName(test.first), Listeners: 8}
			other := sourceStats{Name: sourceName(test.other), Listeners: 5}
			c, srv := newTestCollector(t, statusPage(t, first, other))
			var logs bytes.Buffer
			c.Logger = logger.NewWithWriter(&logs)
			charts := newSourceCharts(t, c)

			assert.Equal(t, map[string]int64{test.first: 8}, charts.collect())
			assert.Contains(t, logs.String(), "its chart ID is taken by")
			id := charts.publishedIDs[test.first]

			// The first source keeps its chart when Icecast changes the order.
			logs.Reset()
			srv.page = statusPage(t, other, first)
			assert.Equal(t, map[string]int64{test.first: 8}, charts.collect())
			assert.Empty(t, logs.String(), "the warning is not repeated in every collection")

			// The chart of the first source is removed before the other source gets one.
			srv.page = statusPage(t, other)
			assert.Empty(t, charts.collect())
			assert.Equal(t, map[string]int64{test.other: 5}, charts.collect())
			assert.Equal(t, id, charts.publishedIDs[test.other])
		})
	}
}

func TestCollector_SourcesWithSimilarNames(t *testing.T) {
	c, _ := newTestCollector(t, statusPage(t,
		sourceStats{Name: "Rock", Listeners: 1},
		sourceStats{Name: "\tRock", Listeners: 2},
		sourceStats{Name: "Rock ", Listeners: 3},
		sourceStats{Name: "rock", Listeners: 4},
	))
	assert.Equal(t, map[string]int64{"Rock": 1, "\tRock": 2, "Rock ": 3, "rock": 4}, newSourceCharts(t, c).collect())
}

// sourceCharts follows the source charts that the chart engine creates and removes over consecutive collections.
type sourceCharts struct {
	t            *testing.T
	c            *Collector
	engine       *chartengine.Engine
	names        map[string]string // source name by chart ID
	publishedIDs map[string]string // last published chart ID by source name
}

func newSourceCharts(t *testing.T, c *Collector) *sourceCharts {
	return &sourceCharts{
		t:            t,
		c:            c,
		engine:       collecttest.NewChartEngine(t, c),
		names:        make(map[string]string),
		publishedIDs: make(map[string]string),
	}
}

// collect runs a collection and returns the listeners on the chart of each source.
func (s *sourceCharts) collect() map[string]int64 {
	s.t.Helper()
	plan := collecttest.CollectPlan(s.t, s.c, s.engine)

	listeners := make(map[string]int64)
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			s.names[action.ChartID] = action.Labels["source"]
		case chartengine.RemoveChartAction:
			delete(s.names, action.ChartID)
		case chartengine.UpdateChartAction:
			require.Len(s.t, action.Values, 1)
			listeners[s.names[action.ChartID]] = action.Values[0].Int64
		}
	}
	assert.Len(s.t, listeners, len(s.names), "every chart has a reading")

	published, err := chartemit.InspectPlan(plan, chartemit.EmitEnv{TypeID: "icecast_test"})
	require.NoError(s.t, err)
	for _, chart := range published.Charts {
		if name, ok := s.names[chart.SourceChartID]; ok {
			s.publishedIDs[name] = chart.WireChartID
		}
	}
	return listeners
}
