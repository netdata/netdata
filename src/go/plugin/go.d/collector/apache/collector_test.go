// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, fixture(t, "config.json"), fixture(t, "config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		url     string
		wantErr bool
	}{
		"default":                {url: New().URL},
		"without auto parameter": {url: "http://127.0.0.1/server-status"},
		"empty URL":              {wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = test.url
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_ChartTemplate(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	charts, err := collecttest.ChartTemplateCharts(template)
	require.NoError(t, err)
	for _, id := range []string{"collector-go.d.plugin-apache", "collector-go.d.plugin-httpd"} {
		module, err := collecttest.DecodeMetadataModule(metadata, id)
		require.NoError(t, err)
		assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil), id)
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		file string
		want map[string]float64
	}{
		"simple event": {
			file: "simple-status-mpm-event.txt",
			want: map[string]float64{
				"workers_busy":       1,
				"workers_idle":       74,
				"connections_total":  0,
				"async_keepalive":    0,
				"async_closing":      0,
				"async_writing":      0,
				"scoreboard_waiting": 74,
				"scoreboard_sending": 1,
				"scoreboard_open":    325,
			},
		},
		"extended event": {
			file: "extended-status-mpm-event.txt",
			want: map[string]float64{
				"workers_busy":           1,
				"workers_idle":           99,
				"connections_total":      0,
				"async_keepalive":        0,
				"async_closing":          0,
				"async_writing":          0,
				"scoreboard_waiting":     99,
				"scoreboard_sending":     1,
				"scoreboard_open":        300,
				"extended_accesses":      9,
				"extended_kbytes":        12,
				"extended_req_per_sec":   3515,
				"extended_bytes_per_sec": 4800000,
				"extended_bytes_per_req": 136533000,
				"extended_uptime":        256,
			},
		},
		"extended prefork": {
			file: "extended-status-mpm-prefork.txt",
			want: map[string]float64{
				"workers_busy":           70,
				"workers_idle":           1037,
				"scoreboard_waiting":     3,
				"scoreboard_sending":     0,
				"scoreboard_open":        3,
				"extended_accesses":      120358784,
				"extended_kbytes":        4252382776,
				"extended_req_per_sec":   16978100,
				"extended_bytes_per_sec": 614250000000,
				"extended_bytes_per_req": 3617880000,
				"extended_uptime":        708904,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := statusCollector(t, string(fixture(t, test.file)))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			require.NoError(t, collectCycle(t.Context(), c))
			for _, state := range []string{"starting", "reading", "keepalive", "dns_lookup", "closing", "logging", "finishing", "idle_cleanup"} {
				test.want["scoreboard_"+state] = 0
			}
			assert.Equal(t, test.want, readings(c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectionErrors(t *testing.T) {
	tests := map[string]struct {
		body      string
		code      int
		truncated bool
		refused   bool
	}{
		"Lighttpd after valid totals": {body: string(fixture(t, "lighttpd-status.txt"))},
		"unrecognized response":       {body: "hello and\n goodbye"},
		"invalid numbers":             {body: "Uptime: -\nReqPerSec: NaN\nBytesPerSec: +Inf\nBytesPerReq: 1e300\n"},
		"interrupted response":        {body: "BusyWorkers: 1\n", truncated: true},
		"HTTP error":                  {code: http.StatusNotFound},
		"connection refused":          {refused: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if test.truncated {
					w.Header().Set("Content-Length", "100")
				}
				if test.code != 0 {
					w.WriteHeader(test.code)
				}
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(srv.Close)
			if test.refused {
				srv.Close()
			}
			c := testCollector(t, srv.URL)
			require.Error(t, c.Check(t.Context()))
			require.Error(t, collectCycle(t.Context(), c))
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_LargeScoreboard(t *testing.T) {
	// A worker slot takes one byte. A complete scoreboard can exceed the
	// scanner's default line size even when the response is well within the HTTP limit.
	const open = bufio.MaxScanTokenSize
	slots := "_SSRRRWWWWKKKKKDDDDDDCCCCCCCLLLLLLLLGGGGGGGGGIIIIIIIIII" + strings.Repeat(".", open)
	c, _ := statusCollector(t, "BusyWorkers: 3\nScoreboard: "+slots+"\nIdleWorkers: 1\n")
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, map[string]float64{
		"workers_busy":            3,
		"workers_idle":            1,
		"scoreboard_waiting":      1,
		"scoreboard_starting":     2,
		"scoreboard_reading":      3,
		"scoreboard_sending":      4,
		"scoreboard_keepalive":    5,
		"scoreboard_dns_lookup":   6,
		"scoreboard_closing":      7,
		"scoreboard_logging":      8,
		"scoreboard_finishing":    9,
		"scoreboard_idle_cleanup": 10,
		"scoreboard_open":         open,
	}, readings(c))
}

func TestCollector_ChartSelection(t *testing.T) {
	c, respond := statusCollector(t, "BusyWorkers: 0\nIdleWorkers: 1\nScoreboard: _\n")
	require.NoError(t, c.Check(t.Context()))
	respond(string(fixture(t, "extended-status-mpm-event.txt")))
	require.NoError(t, collectCycle(t.Context(), c))
	got := readings(c)
	assert.Equal(t, 99.0, got["workers_idle"])
	assert.NotContains(t, got, "connections_total")
	assert.NotContains(t, got, "async_keepalive")
	assert.NotContains(t, got, "extended_accesses")
}

func TestCollector_GapsAndRecovery(t *testing.T) {
	full := string(fixture(t, "extended-status-mpm-event.txt"))
	c, respond := statusCollector(t, full)
	require.NoError(t, c.Check(t.Context()))
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	// Only one reading survives the probe. Keep the selected dimensions through
	// a gap longer than both chart expiry and metric retention.
	respond("BusyWorkers: 0\nIdleWorkers: invalid\nBytesPerReq: NaN\n")
	var first map[string][]string
	for range 12 {
		dims, values := planReadings(t, c, engine)
		if first == nil {
			first = dims
		}
		assert.Equal(t, first, dims)
		assert.Equal(t, []int64{0}, values)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, uint64(12), c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	respond(full)
	recovered, values := planReadings(t, c, engine)
	assert.Equal(t, first, recovered)
	assert.Len(t, values, len(readings(c)))
	assert.Equal(t, 9.0, readings(c)["extended_accesses"])
}

func planReadings(t *testing.T, c *Collector, engine *chartengine.Engine) (map[string][]string, []int64) {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	dimensions := make(map[string][]string)
	var values []int64
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Empty(t, a.Labels)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				dimensions[a.ChartID] = append(dimensions[a.ChartID], v.Name)
				if !v.IsEmpty {
					values = append(values, v.Int64)
				}
			}
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
			t.Fatalf("unexpected removal: %v", a)
		}
	}
	require.NoError(t, attempt.Commit())
	return dimensions, values
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cc := store.CycleController()
	cc.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cc.AbortCycle()
		return err
	}
	return cc.CommitCycleSuccess()
}

func readings(c *Collector) map[string]float64 {
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, v float64) {
		got[name] = v
	})
	return got
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func statusCollector(t *testing.T, body string) (*Collector, func(string)) {
	t.Helper()
	var response atomic.Value
	response.Store(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, response.Load().(string))
	}))
	t.Cleanup(srv.Close)
	return testCollector(t, srv.URL), func(body string) { response.Store(body) }
}

func testCollector(t *testing.T, url string) *Collector {
	t.Helper()
	c := New()
	c.URL = url + "/server-status?auto"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
