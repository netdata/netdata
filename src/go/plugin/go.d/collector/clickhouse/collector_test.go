// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataRespSystemAsyncMetrics, _ = os.ReadFile("testdata/resp_system_async_metrics.csv")
	dataRespSystemMetrics, _      = os.ReadFile("testdata/resp_system_metrics.csv")
	dataRespSystemEvents, _       = os.ReadFile("testdata/resp_system_events.csv")
	dataRespSystemParts, _        = os.ReadFile("testdata/resp_system_parts.csv")
	dataRespSystemDisks, _        = os.ReadFile("testdata/resp_system_disks.csv")
	dataRespLongestQueryTime, _   = os.ReadFile("testdata/resp_longest_query_time.csv")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":             dataConfigJSON,
		"dataConfigYAML":             dataConfigYAML,
		"dataRespSystemAsyncMetrics": dataRespSystemAsyncMetrics,
		"dataRespSystemMetrics":      dataRespSystemMetrics,
		"dataRespSystemEvents":       dataRespSystemEvents,
		"dataRespSystemParts":        dataRespSystemParts,
		"dataRespSystemDisks":        dataRespSystemDisks,
		"dataRespLongestQueryTime":   dataRespLongestQueryTime,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		wantFail bool
		config   Config
	}{
		"success with default": {
			config: New().Config,
		},
		"fail when URL not set": {
			wantFail: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			t.Cleanup(func() { c.Cleanup(context.Background()) })

			if test.wantFail {
				assert.Error(t, c.Init(t.Context()))
			} else {
				assert.NoError(t, c.Init(t.Context()))
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	c := newTestCollector(t, serverData())

	require.NoError(t, c.Check(t.Context()))
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, serverData())

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	for series, want := range map[string]float64{
		"events_FileOpen":                                        1568962,
		"metrics_MemoryTracking":                                 1270999152,
		"async_metrics_Uptime":                                   64380.292003818,
		"longest_running_query_time":                             73.8,
		`disk_free_space_bytes{disk_name="default"}`:             165494767616,
		`disk_used_space_bytes{disk_name="default"}`:             45184565248,
		`table_size_bytes{database="system",table="metric_log"}`: 18302533,
		`table_parts{database="system",table="query_log"}`:       5,
		`table_rows{database="system",table="trace_log"}`:        1733076,
	} {
		value, ok := got[series]
		if assert.True(t, ok, series) {
			assert.InEpsilon(t, want, value, 1e-9, series)
		}
	}
}

func TestCollector_Events(t *testing.T) {
	data := serverData()
	c := newTestCollector(t, data)

	// ClickHouse counts some queries only as failed, for example those with a syntax error, so there can be more failed
	// queries than started ones. After a restart it starts over, without the events.
	for _, step := range []struct {
		events string
		want   map[string]float64
	}{
		{
			events: "Query,8\nSelectQuery,3\nInsertQuery,5\nFailedQuery,42\nFailedSelectQuery,40\nFailedInsertQuery,2",
			want: map[string]float64{
				"events_Query": 8, "events_FailedQuery": 42,
				"events_SelectQuery": 3, "events_FailedSelectQuery": 40,
				"events_InsertQuery": 5, "events_FailedInsertQuery": 2,
			},
		},
		{
			events: "Query,1\nNotCharted,5",
			want:   map[string]float64{"events_Query": 1},
		},
	} {
		data[queryEvents] = "event,value\n" + step.events
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)

		maps.DeleteFunc(got, func(series string, value float64) bool {
			return !strings.HasPrefix(series, "events_") || value == 0
		})
		assert.Equal(t, step.want, got)
	}

	_, ok := c.MetricStore().Read().Value("events_FailedQuery", nil)
	assert.True(t, ok, "an event that the server does not list is 0")
}

func TestCollector_ReplacedEvents(t *testing.T) {
	tests := map[string]struct {
		event string
	}{
		"before ClickHouse 24.8": {event: "MergesTimeMilliseconds"},
		"since ClickHouse 24.8":  {event: "MergeTotalMilliseconds"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := serverData()
			data[queryEvents] = "event,value\n" + test.event + ",1500\n"

			got, err := collecttest.CollectScalarSeries(newTestCollector(t, data))

			require.NoError(t, err)
			assert.Equal(t, 1500.0, got["events_MergeTotalMilliseconds"])
		})
	}
}

func TestCollector_ServerWithoutSomeMetrics(t *testing.T) {
	data := serverData()
	data[queryMetrics] = "metric,value\nQuery,3\nNotCharted,5"
	data[queryAsyncMetrics] = "metric,value\nReplicasMaxAbsoluteDelay,3.5\nUptime,nan"
	c := newTestCollector(t, data)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	maps.DeleteFunc(got, func(series string, _ float64) bool {
		return !strings.HasPrefix(series, "metrics_") && !strings.HasPrefix(series, "async_metrics_")
	})
	assert.Equal(t, map[string]float64{
		"metrics_Query":                          3,
		"async_metrics_ReplicasMaxAbsoluteDelay": 3500,
	}, got)
}

func TestCollector_TableInventory(t *testing.T) {
	data := serverData()
	c := newTestCollector(t, data)

	for _, step := range []struct {
		parts string
		want  map[string]float64
	}{
		{
			parts: "db,kept,10,1,100\ndb,dropped,20,2,200",
			want:  map[string]float64{`{database="db",table="kept"}`: 10, `{database="db",table="dropped"}`: 20},
		},
		{
			parts: "db,kept,11,1,110\ndb,created,30,3,300",
			want:  map[string]float64{`{database="db",table="kept"}`: 11, `{database="db",table="created"}`: 30},
		},
	} {
		data[queryParts] = "database,table,bytes,parts,rows\n" + step.parts
		series, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)

		got := make(map[string]float64)
		for name, value := range series {
			if labels, ok := strings.CutPrefix(name, "table_size_bytes"); ok {
				got[labels] = value
			}
		}
		assert.Equal(t, step.want, got)
		assert.Len(t, c.metrics.tables, len(step.want), "the gauges of a dropped table stay in memory")
	}
}

func TestCollector_Errors(t *testing.T) {
	const failed = "" // the server replies with an error
	tests := map[string]struct {
		query     string
		response  string
		wantError string
	}{
		"events query fails":               {queryEvents, failed, "system.events: "},
		"metrics query fails":              {queryMetrics, failed, "system.metrics: "},
		"asynchronous metrics query fails": {queryAsyncMetrics, failed, "system.asynchronous_metrics: "},
		"parts query fails":                {queryParts, failed, "system.parts: "},
		"disks query fails":                {queryDisks, failed, "system.disks: "},
		"processes query fails":            {queryProcesses, failed, "system.processes: "},
		"response is not CSV":              {queryEvents, "hello and\n goodbye", "unexpected CSV columns"},
		"columns in another order":         {queryDisks, "name,total_space,free_space\ndisk,30,10\n", "unexpected CSV columns"},
		"row without a column":             {queryParts, "database,table,bytes,parts,rows\ndb,t,12,1\n", "wrong number of fields"},
		"only unknown events":              {queryEvents, "event,value\nUnknown,5\n", "no known values returned"},
		"no metrics":                       {queryMetrics, "metric,value\n", "no known values returned"},
		"no query time":                    {queryProcesses, "longest_query\n", "invalid syntax"},
		"query time is not a number":       {queryProcesses, "longest_query\nnan\n", "not a finite number"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := serverData()
			data[test.query] = test.response
			c := newTestCollector(t, data)

			require.ErrorContains(t, c.Check(t.Context()), test.wantError)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantError)
		})
	}
}

func TestCollector_TopQueries(t *testing.T) {
	var topQueries string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, ok := strings.CutSuffix(r.URL.Query().Get("query"), " FORMAT JSON")
		switch {
		case !ok:
			w.WriteHeader(http.StatusInternalServerError)
		case strings.Contains(query, "FROM system.columns"):
			_, _ = w.Write([]byte(`{"data":[{"name":"query"}]}`))
		default:
			topQueries = query
			_, _ = w.Write([]byte(`{"data":[{"query":"SELECT 1","calls":"2"}]}`))
		}
	}))
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	c.Functions.TopQueries.Limit = 7
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	resp := c.funcRouter.Handle(t.Context(), "top-queries", funcapi.ResolvedParams{})

	require.Equal(t, http.StatusOK, resp.Status, resp.Message)
	assert.Equal(t, [][]any{{"SELECT 1", int64(2)}}, resp.Data)
	assert.Contains(t, topQueries, "LIMIT 7")
}

// The timeout of the job applies to the HTTP client, so it ends a query before a longer Top Queries timeout does.
func TestCollector_TopQueriesJobTimeout(t *testing.T) {
	for name, slowQuery := range map[string]string{
		"columns query":     "FROM system.columns",
		"top queries query": "FROM system.query_log",
	} {
		t.Run(name, func(t *testing.T) {
			stop := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Query().Get("query"), slowQuery) {
					<-stop
					return
				}
				_, _ = w.Write([]byte(`{"data":[{"name":"query"}]}`))
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() { close(stop) })

			c := New()
			c.URL = srv.URL
			c.Timeout = confopt.Duration(200 * time.Millisecond)
			c.Functions.TopQueries.Timeout = confopt.Duration(time.Minute)
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(context.Background()) })

			resp := c.funcRouter.Handle(t.Context(), "top-queries", funcapi.ResolvedParams{})

			assert.Equal(t, http.StatusGatewayTimeout, resp.Status, resp.Message)
		})
	}
}

// serverData returns a response for each query of a poll.
func serverData() map[string]string {
	return map[string]string{
		queryEvents:       string(dataRespSystemEvents),
		queryMetrics:      string(dataRespSystemMetrics),
		queryAsyncMetrics: string(dataRespSystemAsyncMetrics),
		queryParts:        string(dataRespSystemParts),
		queryDisks:        string(dataRespSystemDisks),
		queryProcesses:    string(dataRespLongestQueryTime),
	}
}

// newTestCollector returns an initialized collector of a server with the data. The server fails the other queries.
func newTestCollector(t *testing.T, data map[string]string) *Collector {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query, ok := strings.CutSuffix(r.URL.Query().Get("query"), " FORMAT CSVWithNames")
		if !ok || data[query] == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(data[query]))
	}))
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
