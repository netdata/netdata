// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import (
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{},
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	for name, prepare := range map[string]func(*Collector){
		"empty URL":              func(c *Collector) { c.URL = "" },
		"invalid plugin pattern": func(c *Collector) { c.PermitPlugin = `bad\` },
		"missing CA":             func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			prepare(c)
			assert.Error(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	fixture := string(readFile(t, "testdata/plugins.json"))
	tests := map[string]struct {
		body   string
		permit string
		want   map[string]float64
	}{
		"monitor agent": {
			body: fixture,
			want: map[string]float64{
				`retry_count{plugin_id="output_stdout"}`:          0,
				`retry_count{plugin_id="output_td"}`:              0,
				`buffer_queue_length{plugin_id="output_td"}`:      0,
				`buffer_total_queued_size{plugin_id="output_td"}`: 0,
			},
		},
		"exclude by plugin ID": {
			body:   fixture,
			permit: "!output_td output_*",
			want:   map[string]float64{`retry_count{plugin_id="output_stdout"}`: 0},
		},
		"independently reported fields": {
			body: `{"plugins":[
				{"plugin_id":"file.local","retry_count":null,"buffer_queue_length":3,"buffer_total_queued_size":165},
				{"plugin_id":"object:960","retry_count":7},
				{"plugin_id":"input","retry_count":null}
			]}`,
			want: map[string]float64{
				`retry_count{plugin_id="object:960"}`:              7,
				`buffer_queue_length{plugin_id="file.local"}`:      3,
				`buffer_total_queued_size{plugin_id="file.local"}`: 165,
			},
		},
		"no plugins":   {body: `{"plugins":[]}`},
		"no readings":  {body: `{"plugins":[{"plugin_id":"input","retry_count":null}]}`},
		"all filtered": {body: fixture, permit: "input_*"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, test.body, test.permit)
			err := c.Check(t.Context())
			if len(test.want) == 0 {
				assert.ErrorContains(t, err, "no metrics collected")
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			if len(test.want) == 0 {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectErrors(t *testing.T) {
	for name, body := range map[string]string{
		"HTTP error":      "",
		"invalid JSON":    "not JSON",
		"missing plugins": `{}`,
		"null list":       `{"plugins":null}`,
		"invalid reading": `{"plugins":[{"plugin_id":"a","retry_count":4},{"plugin_id":"b","retry_count":"bad"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, body, "")
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_PluginDimensions(t *testing.T) {
	const (
		both = `{"plugins":[{"plugin_id":"out.one","retry_count":7},{"plugin_id":"out_one","retry_count":2}]}`
		one  = `{"plugins":[{"plugin_id":"out_one","retry_count":0}]}`
	)
	c, respond := newTestCollector(t, both, "")
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan { return collecttest.CollectPlan(t, c, engine) }

	check := func(plan chartengine.Plan, want map[string]float64, gaps, added, removed []string) {
		t.Helper()
		values := make(map[string]float64)
		var empty, created, retired []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				assert.Empty(t, a.Labels)
			case chartengine.CreateDimensionAction:
				created = append(created, a.Name)
			case chartengine.RemoveDimensionAction:
				retired = append(retired, a.Name)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						empty = append(empty, v.Name)
					} else {
						values[v.Name] = v.Float64
					}
				}
			case chartengine.RemoveChartAction, chartengine.UpdateChartLabelsAction:
				t.Fatalf("unexpected action: %+v", a)
			}
		}
		assert.Equal(t, want, values)
		assert.ElementsMatch(t, gaps, empty)
		assert.ElementsMatch(t, added, created)
		assert.ElementsMatch(t, removed, retired)
	}

	all := map[string]float64{"out.one": 7, "out_one": 2}
	active := map[string]float64{"out_one": 0}
	missing := []string{"out.one"}
	check(poll(), all, nil, []string{"out.one", "out_one"}, nil)
	respond(one)
	check(poll(), active, missing, nil, nil)
	assert.NotContains(t, c.metrics, "out.one")

	// The error must not cause retirement on the fourth successful miss.
	respond("")
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	respond(one)
	for range 3 {
		check(poll(), active, missing, nil, nil)
	}
	check(poll(), active, missing, nil, missing)
	for range 12 {
		check(poll(), active, nil, nil, nil)
	}
	respond(both)
	check(poll(), all, nil, missing, nil)
}

func TestCollector_LateBufferReading(t *testing.T) {
	const (
		early = `{"plugins":[{"plugin_id":"file","retry_count":0}]}`
		late  = `{"plugins":[{"plugin_id":"file","retry_count":0,"buffer_queue_length":9}]}`
	)
	c, respond := newTestCollector(t, early, "")
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)

	respond(late)
	plan := collecttest.CollectPlan(t, c, engine)
	var readings []int64
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range a.Values {
				assert.Equal(t, "file", v.Name)
				assert.False(t, v.IsEmpty)
				readings = append(readings, v.Int64)
			}
		}
	}
	assert.ElementsMatch(t, []int64{0, 9}, readings)
}

func TestCollector_EmptyInventory(t *testing.T) {
	const body = `{"plugins":[{"plugin_id":"file","retry_count":7,"buffer_queue_length":3,"buffer_total_queued_size":165}]}`
	c, respond := newTestCollector(t, body, "")
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan { return collecttest.CollectPlan(t, c, engine) }
	var created, removed, recovered []string
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			created = append(created, a.ChartID)
		}
	}
	require.NotEmpty(t, created)

	respond(`{"plugins":[]}`)
	for i := 1; i <= 12; i++ {
		for _, action := range poll().Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				assert.Equal(t, 5, i)
				removed = append(removed, a.ChartID)
			}
		}
	}
	assert.ElementsMatch(t, created, removed)
	respond(body)
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			recovered = append(recovered, a.ChartID)
		}
	}
	assert.ElementsMatch(t, created, recovered)
}

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, nil)
}

func newTestCollector(t *testing.T, body, permit string) (*Collector, func(string)) {
	t.Helper()
	var response atomic.Value
	respond := func(body string) { response.Store(body) }
	respond(body)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/prefix/tenant/api/plugins.json?debug=0", r.RequestURI)
		data := response.Load().(string)
		if data == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(data))
	}))
	t.Cleanup(server.Close)

	c := New()
	c.URL = server.URL + "/prefix%2Ftenant?debug=0"
	c.PermitPlugin = permit
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c, respond
}
