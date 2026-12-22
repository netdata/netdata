// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestArtifacts(t *testing.T) {
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), c.ChartTemplateYAML(), nil)
	// The existing DynCfg form retries detection, while a file job defaults to no retry.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["icecast"], c.Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		url     string
		wantErr bool
	}{
		"defaults":    {url: New().URL},
		"missing URL": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = tc.url
			err := c.Init(t.Context())
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want map[string]float64
	}{
		"single source": {
			body: string(readFile(t, "testdata/stats_single_source.json")),
			want: map[string]float64{`source_listeners{source="abc"}`: 1},
		},
		"multiple sources": {
			body: string(readFile(t, "testdata/stats_multi_source.json")),
			want: map[string]float64{
				`source_listeners{source="abc"}`: 1,
				`source_listeners{source="efg"}`: 10,
			},
		},
		"leading tab and trailing ASCII space keep distinct IDs": {
			body: `{"icestats":{"source":[
				{"server_name":"Rock","listeners":1},
				{"server_name":"\tRock","listeners":2},
				{"server_name":"Rock ","listeners":3}
			]}}`,
			want: map[string]float64{
				`source_listeners{source="Rock"}`:   1,
				`source_listeners{source="\tRock"}`: 2,
				`source_listeners{source="Rock "}`:  3,
			},
		},
		"skip unnamed sources and use the last count for repeated names": {
			body: `{"icestats":{"source":[
				{"listeners":7},
				{"server_name":"Radio FM","listeners":9},
				{"server_name":"Radio FM","listeners":0}
			]}}`,
			want: map[string]float64{`source_listeners{source="Radio FM"}`: 0},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := testCollector(t, tc.body)
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	for name, body := range map[string]string{
		"no sources":             string(readFile(t, "testdata/stats_no_sources.json")),
		"empty array":            `{"icestats":{"source":[]}}`,
		"unexpected JSON":        `{"other":{}}`,
		"invalid source type":    `{"icestats":{"source":123}}`,
		"invalid listener count": `{"icestats":{"source":{"server_name":"abc","listeners":"many"}}}`,
		"invalid JSON":           "not JSON",
		"connection refused":     "",
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := testCollector(t, body)
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	c, _ := testCollector(t, string(readFile(t, "testdata/stats_single_source.json")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_SourceLifecycle(t *testing.T) {
	const both = `{"icestats":{"source":[{"server_name":"news","listeners":2},{"server_name":"news_fm","listeners":5}]}}`
	const fm = `{"icestats":{"source":{"server_name":"news_fm","listeners":3}}}`
	const unnamed = `{"icestats":{"source":{"listeners":4}}}`
	c, respond := testCollector(t, both)
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan {
		t.Helper()
		return collecttest.CollectPlan(t, c, engine)
	}
	created := sourceCharts(poll())
	require.NotEmpty(t, created["news"])
	require.NotEmpty(t, created["news_fm"])
	require.NotEqual(t, created["news"], created["news_fm"])

	// An unsuccessful request must not age charts or publish new readings.
	respond(string(readFile(t, "testdata/stats_no_sources.json")))
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	// A successful inventory retires just the missing source, even if its name
	// prefixes a surviving source. Keep collecting beyond store retention.
	respond(fm)
	assert.Equal(t, []string{created["news"]}, removedCharts(poll()))
	for range 12 {
		plan := poll()
		assert.Empty(t, sourceCharts(plan))
		assert.Empty(t, removedCharts(plan))
		assert.Equal(t, []int64{3}, chartReadings(plan, created["news_fm"]))
	}
	respond(both)
	assert.Equal(t, map[string]string{"news": created["news"]}, sourceCharts(poll()))

	// An unnamed source is not enough for detection, but a nonempty inventory
	// with no named sources still removes previously charted sources.
	respond(unnamed)
	assert.ElementsMatch(t, []string{created["news"], created["news_fm"]}, removedCharts(poll()))
	assert.Error(t, c.Check(t.Context()))
}

func TestCollector_SourceCollision(t *testing.T) {
	const single = `{"icestats":{"source":{"server_name":%q,"listeners":8}}}`
	const pair = `{"icestats":{"source":[{"server_name":%q,"listeners":8},{"server_name":%q,"listeners":5}]}}`
	for name, tc := range map[string]struct {
		first string
		other string
	}{
		"dot":                 {first: "radio.one", other: "radio_one"},
		"space":               {first: "radio one", other: "radio_one"},
		"backslash":           {first: `Rock\FM`, other: "Rock_FM"},
		"apostrophe":          {first: "Rock'FM", other: "RockFM"},
		"blank suffix":        {first: "\u00a0", other: "\u2003"},
		"trailing whitespace": {first: "Rock", other: "Rock\u00a0"},
		"line breaks":         {first: "Rock\rFM", other: "Rock\nFM"},
	} {
		t.Run(name, func(t *testing.T) {
			c, respond := testCollector(t, fmt.Sprintf(pair, tc.first, tc.other))
			var logs bytes.Buffer
			c.Logger = logger.NewWithWriter(&logs)
			require.NoError(t, c.Check(t.Context()))
			assert.Contains(t, logs.String(), "level=warn")
			logs.Reset()

			// Reverse the order after detection. Only the original source's fresh count belongs on the chart.
			respond(fmt.Sprintf(pair, tc.other, tc.first))
			engine := collecttest.NewChartEngine(t, c)
			plan := collecttest.CollectPlan(t, c, engine)
			created := sourceCharts(plan)
			require.NotEmpty(t, created[tc.first])
			assert.NotContains(t, created, tc.other)
			assert.Empty(t, logs.String(), "repeated collisions should be rate limited")
			assert.Equal(t, []int64{5}, chartReadings(plan, created[tc.first]))

			// Retire the old owner before the other source reuses the ID with its own label.
			respond(fmt.Sprintf(single, tc.other))
			assert.Equal(t, []string{created[tc.first]}, removedCharts(collecttest.CollectPlan(t, c, engine)))
			next := collecttest.CollectPlan(t, c, engine)
			otherID := sourceCharts(next)[tc.other]
			require.NotEmpty(t, otherID)
			assert.Equal(t, []int64{8}, chartReadings(next, otherID))
			assert.Equal(t, wireChartID(t, plan), wireChartID(t, next))
		})
	}
}

func wireChartID(t *testing.T, plan chartengine.Plan) string {
	t.Helper()
	got, err := chartemit.InspectPlan(plan, chartemit.EmitEnv{TypeID: "icecast_test"})
	require.NoError(t, err)
	require.Len(t, got.Charts, 1)
	return got.Charts[0].WireChartID
}

func chartReadings(plan chartengine.Plan, id string) []int64 {
	var readings []int64
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok || update.ChartID != id {
			continue
		}
		for _, value := range update.Values {
			if !value.IsEmpty {
				readings = append(readings, value.Int64)
			}
		}
	}
	return readings
}

func sourceCharts(plan chartengine.Plan) map[string]string {
	ids := make(map[string]string)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			ids[create.Labels["source"]] = create.ChartID
		}
	}
	return ids
}

func removedCharts(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if remove, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, remove.ChartID)
		}
	}
	return ids
}

func testCollector(t *testing.T, body string) (*Collector, func(string)) {
	t.Helper()
	var response atomic.Value
	respond := func(body string) { response.Store(body) }
	respond(body)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status-json.xsl", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(response.Load().(string)))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	if body == "" {
		srv.Close() // connection refused
	}
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, respond
}
