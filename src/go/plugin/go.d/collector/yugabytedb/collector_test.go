// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		change   func(*Config)
		wantFail bool
	}{
		"default config": {
			change: func(*Config) {},
		},
		"URL is not set": {
			change:   func(cfg *Config) { cfg.URL = "" },
			wantFail: true,
		},
		"CA file does not exist": {
			change:   func(cfg *Config) { cfg.TLSCA = "testdata/missing.pem" },
			wantFail: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.change(&c.Config)

			err := c.Init(t.Context())

			if test.wantFail {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(t.Context()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() {
		c.Cleanup(t.Context())
		c.Cleanup(t.Context())
	})
}

func TestCollector_Check(t *testing.T) {
	c, _ := newTestCollector(t, metricLine("yb.ysqlserver", metricYSQLConnections, 1))

	require.NoError(t, c.Check(t.Context()))

	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq, "Check must not publish metrics")
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]map[string]float64{
		"master": {
			`master_client_operations{operation="GetTableLocations"}`:                30392,
			`master_client_latency{operation="GetTableLocations"}`:                   1556670,
			`master_ddl_operations{operation="GetTableSchema"}`:                      30386,
			`master_ddl_latency{operation="GetTableSchema"}`:                         2398868,
			`rpc_operations{operation="GetNodeInstance",service="ConsensusService"}`: 1,
			`rpc_latency{operation="GetNodeInstance",service="ConsensusService"}`:    570,
			`rpc_received{operation="Read",service="TabletServerService"}`:           8118,
			`rpc_sent{operation="Read",service="TabletServerService"}`:               3010360,
		},
		"tserver": {
			`rpc_operations{operation="Write",service="TabletServerService"}`: 30245,
			`rpc_latency{operation="Write",service="TabletServerService"}`:    514906289,
			`rpc_received{operation="Write",service="TabletServerService"}`:   77026294,
			`rpc_sent{operation="Write",service="TabletServerService"}`:       2267216,
		},
		"ycql": {
			`ycql_statements{statement="SelectStmt"}`: 161,
			`ycql_latency{statement="SelectStmt"}`:    241399,
			`ycql_statements{statement="OtherStmts"}`: 0,
		},
		"ysql": {
			`ysql_statements{statement="CommitStmt"}`: 0,
			"ysql_connections_available":              299,
			"ysql_connections_used":                   1,
			"ysql_connections_active":                 0,
			"ysql_connections_established":            1,
			"ysql_connections_over_limit":             0,
		},
	}

	for server, want := range tests {
		t.Run(server, func(t *testing.T) {
			c, _ := newTestCollector(t, string(readFile(t, "testdata/v2.23.1/"+server+"-metrics.txt")))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			for name, value := range want {
				if assert.Contains(t, got, name) {
					assert.Equal(t, value, got[name], name)
				}
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectSkipsMetrics(t *testing.T) {
	const statement = "handler_latency_yb_ysqlserver_SQLProcessor_SelectStmt_count"
	tests := map[string]struct {
		metrics string
		want    map[string]float64
	}{
		"values of single tables": {
			metrics: "# TYPE " + statement + " counter\n" +
				statement + `{metric_id="t1"} 1` + "\n" +
				statement + `{metric_id="t2"} 2` + "\n",
		},
		"not a statement": {
			metrics: metricLine("yb.ysqlserver", "handler_latency_yb_ysqlserver_SQLProcessor_Transactions_count", 3),
		},
		"available connections without a limit": {
			metrics: metricLine("yb.ysqlserver", metricYSQLMaxConnections, 0),
		},
		"available connections with a limit": {
			metrics: metricLine("yb.ysqlserver", metricYSQLMaxConnections, 300),
			want: map[string]float64{
				"ysql_connections_available": 299,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, metricLine("yb.ysqlserver", metricYSQLConnections, 1)+test.metrics)
			want := map[string]float64{
				"ysql_connections_used": 1,
			}
			maps.Copy(want, test.want)

			got, err := collecttest.CollectScalarSeries(c)

			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestCollector_CollectWithoutChartedMetrics(t *testing.T) {
	c, _ := newTestCollector(t, metricLine("yb.master", "hybrid_clock_skew", 0))

	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)

	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestCollector_FailedScrapeIsNotPublished(t *testing.T) {
	tests := map[string]struct {
		change    func(*testServer)
		wantError string
	}{
		"not YugabyteDB": {
			change:    func(s *testServer) { s.metrics = "go_goroutines 7\n" },
			wantError: "returned metrics aren't YugabyteDB metrics",
		},
		"metrics without a type": {
			change: func(s *testServer) {
				s.metrics = `handler_latency_yb_ysqlserver_SQLProcessor_SelectStmt_count{metric_id="yb.ysqlserver"} 1` + "\n"
			},
			wantError: "no metrics collected",
		},
		"not a metrics page": {
			change:    func(s *testServer) { s.metrics = "hello and\n goodbye" },
			wantError: "scrape YugabyteDB metrics",
		},
		"HTTP error": {
			change:    func(s *testServer) { s.status = http.StatusNotFound },
			wantError: "404",
		},
		"connection refused": {
			change:    func(s *testServer) { s.server.Close() },
			wantError: "connection refused",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, server := newTestCollector(t, "")
			test.change(server)

			require.ErrorContains(t, c.Check(t.Context()), test.wantError)
			_, err := collecttest.CollectScalarSeries(c)

			require.ErrorContains(t, err, test.wantError)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func readFile(t testing.TB, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func metricLine(metricID, name string, value float64) string {
	return fmt.Sprintf("# TYPE %s gauge\n%s{metric_id=%q} %v\n", name, name, metricID, value)
}

type testServer struct {
	server  *httptest.Server
	status  int
	metrics string
}

func newTestCollector(t testing.TB, metrics string) (*Collector, *testServer) {
	t.Helper()
	server := &testServer{
		status:  http.StatusOK,
		metrics: metrics,
	}
	server.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(server.status)
		_, _ = w.Write([]byte(server.metrics))
	}))
	t.Cleanup(server.server.Close)

	c := New()
	c.URL = server.server.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, server
}
