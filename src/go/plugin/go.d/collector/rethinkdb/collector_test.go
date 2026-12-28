// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   string
	}{
		"defaults": {
			configure: func(*Collector) {},
		},
		"missing address": {
			configure: func(c *Collector) { c.Address = "" },
			wantErr:   "'address' not set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			tc.configure(c)

			err := c.Init(t.Context())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_CleanupBeforeInit(t *testing.T) {
	assert.NotPanics(t, func() { New().Cleanup(t.Context()) })
}

func TestCollector_CleanupClosesConnectionOnce(t *testing.T) {
	conn := &mockConn{
		stats: statsFixture(t),
	}
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())

	assert.Equal(t, 1, conn.closed)
}

func TestCollector_Check(t *testing.T) {
	c := newTestCollector(t, &mockConn{
		stats: statsFixture(t),
	})

	require.NoError(t, c.Check(t.Context()))

	assert.Empty(t, samples(c))
}

func TestCollector_FailedPoll(t *testing.T) {
	for name, tc := range map[string]struct {
		connectErr error
		conn       mockConn
		wantErr    string
	}{
		"connection failed": {
			connectErr: errors.New("connection refused"),
			wantErr:    "connection refused",
		},
		"read failed": {
			conn: mockConn{
				stats: statsFixture(t),
				err:   errors.New("connection reset"),
			},
			wantErr: "connection reset",
		},
		"empty table": {
			wantErr: "the stats table is empty",
		},
		"not JSON": {
			conn: mockConn{
				stats: rows(`{`),
			},
			wantErr: "parse a row of the stats table",
		},
		"row without an id": {
			conn: mockConn{
				stats: rows(`{}`),
			},
			wantErr: "a row of the stats table has no id",
		},
		"server without a UUID": {
			conn: mockConn{
				stats: rows(`{"id":["server"]}`),
			},
			wantErr: "a server in the stats table has no UUID",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &tc.conn)
			if tc.connectErr != nil {
				c.connect = func(Config) (dbConn, error) { return nil, tc.connectErr }
			}

			require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestCollector_PollStopsAtTimeout(t *testing.T) {
	c := newTestCollector(t, &mockConn{
		hangs: true,
	})
	c.Timeout = confopt.Duration(time.Millisecond)

	assert.ErrorIs(t, c.Check(t.Context()), context.DeadlineExceeded)
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, &mockConn{
		stats: statsFixture(t),
	})

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	// The cluster row of the table counts one connection and has no totals: the collector adds up the servers instead.
	assert.Equal(t, map[string]map[string]float64{
		"": {
			"cluster_servers_stats_request_success": 2,
			"cluster_servers_stats_request_timeout": 1,
			"cluster_client_connections":            3,
			"cluster_clients_active":                3,
			"cluster_queries_total":                 27,
			"cluster_read_docs_total":               3,
			"cluster_written_docs_total":            3,
		},
		"some_hostname_182": {
			"success": 1, "timeout": 0,
			"client_connections": 1, "clients_active": 1,
			"queries_total": 13, "read_docs_total": 1, "written_docs_total": 1,
		},
		"pve_deb_work_183": {
			"success": 1, "timeout": 0,
			"client_connections": 2, "clients_active": 2,
			"queries_total": 14, "read_docs_total": 2, "written_docs_total": 2,
		},
		"pve_deb_work_184": {
			"success": 0, "timeout": 1,
		},
	}, samples(c))
}

func TestCollector_ServerTimeoutLeavesGaps(t *testing.T) {
	c := newTestCollector(t, &mockConn{
		stats: rows(
			`{"id":["server","a"],"server":"up"}`,
			`{"id":["server","b"],"server":"down","error":"Timed out. Unable to retrieve stats."}`,
		),
	})

	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	gaps := make(map[string]int)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(_ string, labels metrix.LabelView, v float64) {
		if math.IsNaN(v) {
			server, _ := labels.Get("server_name")
			gaps[server]++
		}
	})
	assert.Equal(t, map[string]int{"down": len(queryEngineFields)}, gaps)
}

func TestCollector_ServerNameFollowsRename(t *testing.T) {
	conn := &mockConn{}
	c := newTestCollector(t, conn)
	engine := collecttest.NewChartEngine(t, c)

	for _, name := range []string{"old", "new"} {
		conn.stats = rows(fmt.Sprintf(`{"id":["server","uuid"],"server":"%s"}`, name))
		collecttest.CollectPlan(t, c, engine)

		got := samples(c)
		assert.Contains(t, got, name)
		assert.Len(t, got, 2, "the cluster and one server")
	}
}

func TestCollector_RunningQueries(t *testing.T) {
	creator := collectorapi.DefaultRegistry["rethinkdb"]
	method := creator.SharedFunctions()[0].ID
	conn := &mockConn{
		stats: statsFixture(t),
		jobs: rows(
			`{"id":["disk_compaction","c1"],"type":"disk_compaction","duration_sec":null,"info":{},"servers":["one"]}`,
			`{"id":["query","q1"],"type":"query","duration_sec":0.5,"servers":["one","two"],"info":{`+
				`"client_address":"127.0.0.1","client_port":42,"query":"r.db(\"test\")","user":"admin"}}`,
		),
	}
	c := newTestCollector(t, conn)
	handler := creator.MethodHandler(runtimeJob{
		collector: c,
	})

	assert.Equal(t, 503, handler.Handle(t.Context(), method, nil).Status, "before the job connects")

	require.NoError(t, c.Check(t.Context()))
	resp := handler.Handle(t.Context(), method, nil)
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, [][]any{
		{"[query q1]", `r.db("test")`, 500.0, "query", "admin", "127.0.0.1", int64(42), "one,two"},
		{"[disk_compaction c1]", "", 0.0, "disk_compaction", "", "", int64(0), "one"},
	}, resp.Data)

	c.Cleanup(t.Context())
	assert.Equal(t, 503, handler.Handle(t.Context(), method, nil).Status, "after the job stops")
}

func newTestCollector(t *testing.T, conn *mockConn) *Collector {
	t.Helper()
	c := New()
	c.connect = func(Config) (dbConn, error) { return conn, nil }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// samples returns the last collected values by server name and metric, without gaps. Cluster metrics have no server name.
func samples(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(metric string, labels metrix.LabelView, v float64) {
		if math.IsNaN(v) {
			return
		}
		if field, ok := labels.Get("measure_field"); ok {
			metric = field
		} else if state, ok := labels.Get(metric); ok {
			metric = state
		}
		server, _ := labels.Get("server_name")
		if out[server] == nil {
			out[server] = make(map[string]float64)
		}
		out[server][metric] = v
	})
	return out
}

func statsFixture(t *testing.T) [][]byte {
	return bytes.Split(bytes.TrimSpace(readFile(t, "testdata/v2.4.4/stats.txt")), []byte("\n"))
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func rows(docs ...string) [][]byte {
	out := make([][]byte, len(docs))
	for i, doc := range docs {
		out[i] = []byte(doc)
	}
	return out
}

type mockConn struct {
	stats  [][]byte
	jobs   [][]byte
	err    error
	hangs  bool
	closed int
}

func (m *mockConn) readSystemTable(ctx context.Context, table string) ([][]byte, error) {
	if m.hangs {
		<-ctx.Done()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch table {
	case "stats":
		return m.stats, m.err
	case "jobs":
		return m.jobs, m.err
	}
	return nil, fmt.Errorf("unexpected table %q", table)
}

func (m *mockConn) close() error {
	m.closed++
	return nil
}

type runtimeJob struct {
	collectorapi.RuntimeJob
	collector *Collector
}

func (j runtimeJob) Collector() any { return j.collector }
