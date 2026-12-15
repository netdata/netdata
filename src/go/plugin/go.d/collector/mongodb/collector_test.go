// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"maps"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer6MongodServerStatus, _ = os.ReadFile("testdata/v6.0.3/mongod-serverStatus.json")
	dataVer6MongosServerStatus, _ = os.ReadFile("testdata/v6.0.3/mongos-serverStatus.json")
	dataVer6DbStats, _            = os.ReadFile("testdata/v6.0.3/dbStats.json")
	dataVer6ReplSetGetStatus, _   = os.ReadFile("testdata/v6.0.3/replSetGetStatus.json")

	dataVer7MongodServerStatus, _ = os.ReadFile("testdata/v7.0.50/mongod-serverStatus.json")

	dataVer8MongodServerStatus, _ = os.ReadFile("testdata/v8.3.18/mongod-serverStatus.json")
	dataVer8MongosServerStatus, _ = os.ReadFile("testdata/v8.3.18/mongos-serverStatus.json")
)

const (
	testPrimary   = "mongodb-primary:27017"
	testSecondary = "mongodb-secondary:27017"
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":             dataConfigJSON,
		"dataConfigYAML":             dataConfigYAML,
		"dataVer6MongodServerStatus": dataVer6MongodServerStatus,
		"dataVer6MongosServerStatus": dataVer6MongosServerStatus,
		"dataVer6DbStats":            dataVer6DbStats,
		"dataVer6ReplSetGetStatus":   dataVer6ReplSetGetStatus,
		"dataVer7MongodServerStatus": dataVer7MongodServerStatus,
		"dataVer8MongodServerStatus": dataVer8MongodServerStatus,
		"dataVer8MongosServerStatus": dataVer8MongosServerStatus,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  func() Config
		wantErr string
	}{
		"default config": {
			config: func() Config { return New().Config },
		},
		"empty URI": {
			config:  func() Config { return Config{} },
			wantErr: "connection URI is empty",
		},
		"invalid databases pattern": {
			config: func() Config {
				cfg := New().Config
				cfg.Databases.Includes = []string{"!@#"}
				return cfg
			},
			wantErr: "init database selector",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config()

			err := collr.Init(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		conn    *mockConn
		failing string
		wantErr bool
	}{
		"standalone":               {conn: newMockStandalone()},
		"replica set member":       {conn: newMockReplicaSet()},
		"mongos":                   {conn: newMockMongos()},
		"connection fails":         {conn: newMockStandalone(), failing: "connect", wantErr: true},
		"server status fails":      {conn: newMockStandalone(), failing: "serverStatus", wantErr: true},
		"database list fails":      {conn: newMockStandalone(), failing: "listDatabaseNames", wantErr: true},
		"one database fails":       {conn: newMockStandalone(), failing: "dbStats local", wantErr: true},
		"replica set status fails": {conn: newMockReplicaSet(), failing: "replSetGetStatus", wantErr: true},
		"shard nodes fail":         {conn: newMockMongos(), failing: "shardNodes", wantErr: true},
		"sharded collections fail": {conn: newMockMongos(), failing: "shardedCollections", wantErr: true},
		"cluster databases fail":   {conn: newMockMongos(), failing: "clusterDatabases", wantErr: true},
		"chunk distribution fails": {conn: newMockMongos(), failing: "shardChunks", wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := newTestCollector(t, test.conn)
			test.conn.failing[test.failing] = true

			err := collr.Check(t.Context())

			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, seriesOf(collr, "", ""), "Check published metrics")
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	admin := map[string]float64{
		"database_collections":  3,
		"database_indexes":      4,
		"database_views":        0,
		"database_documents":    5,
		"database_data_size":    796,
		"database_index_size":   81920,
		"database_storage_size": 61440,
	}

	tests := map[string]struct {
		conn *mockConn
		// wantServer are some of the series of the server.
		wantServer map[string]float64
		// wantEntities are all the series of an entity, by its label.
		wantEntities map[[2]string]map[string]float64
	}{
		"standalone": {
			conn: newMockStandalone(),
			wantServer: map[string]float64{
				"operations_query":         76,
				"documents_scanned":        1760,
				"indexes_scanned":          61,
				"latency_reads_ops":        5111,
				"latency_reads_micros":     1009868,
				"connections_current":      19,
				"connections_created":      77,
				"network_requests":         130530,
				"memory_resident":          185 << 20,
				"memory_virtual":           2883 << 20,
				"asserts_user":             246,
				"cursors_opened_value":     1,
				"transactions_prepared":    0,
				"tcmalloc_allocated":       109050648,
				"wiredtiger_cache_dirty":   456446,
				"wiredtiger_pages_written": 3177,
			},
			wantEntities: map[[2]string]map[string]float64{
				{"database", "admin"}: admin,
				{"lock_type", "global"}: {
					"lock_shared":           0,
					"lock_exclusive":        6,
					"lock_intent_shared":    437905,
					"lock_intent_exclusive": 174228,
				},
				{"repl_set_member", testPrimary}: {},
				{"shard_id", "shard0"}:           {},
			},
		},
		"replica set member": {
			conn: newMockReplicaSet(),
			wantServer: map[string]float64{
				"operations_query": 76,
			},
			wantEntities: map[[2]string]map[string]float64{
				{"database", "admin"}: admin,
				{"repl_set_member", testPrimary}: memberSeries("primary", map[string]float64{
					"member_replication_lag": 4572,
					"member_health_up":       1,
				}),
				{"repl_set_member", testSecondary}: memberSeries("secondary", map[string]float64{
					"member_replication_lag": 4572,
					"member_health_up":       1,
					"peer_uptime":            192370,
					"peer_heartbeat_latency": 1359,
					"peer_ping_rtt":          0,
				}),
			},
		},
		"mongos": {
			conn: newMockMongos(),
			wantServer: map[string]float64{
				"operations_command":            227283,
				"memory_page_faults":            526,
				"shard_nodes_aware":             2,
				"shard_nodes_unaware":           1,
				"shard_databases_partitioned":   2,
				"shard_databases_unpartitioned": 1,
				"shard_collections_partitioned": 5,
				"transactions_total_started":    0,
				// mongos does not report prepared transactions.
				"transactions_prepared": math.NaN(),
			},
			wantEntities: map[[2]string]map[string]float64{
				{"database", "admin"}: admin,
				{"shard_id", "shard0"}: {
					"shard_chunks": 2,
				},
				{"shard_id", "shard1"}: {
					"shard_chunks": 3,
				},
				{"commit_type", "readOnly"}: {
					"commit_success":         0,
					"commit_fail":            0,
					"commit_duration_micros": 0,
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := newTestCollector(t, test.conn)

			require.NoError(t, collr.Check(t.Context()))
			require.NoError(t, collectCycle(t.Context(), collr))

			assertSeriesContain(t, test.wantServer, seriesOf(collr, "", ""))
			for label, want := range test.wantEntities {
				assertSeries(t, want, seriesOf(collr, label[0], label[1]), label)
			}
			collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectCommitTypes(t *testing.T) {
	conn := newMockMongos()
	conn.editStatus = func(s *documentServerStatus) {
		s.Transactions.CommitTypes.SingleWriteShard = documentCommitType{
			Initiated:                12,
			Successful:               7,
			SuccessfulDurationMicros: 3100,
		}
	}
	collr := newTestCollector(t, conn)

	require.NoError(t, collectCycle(t.Context(), collr))

	assertSeries(t, map[string]float64{
		"commit_success":         7,
		"commit_fail":            5,
		"commit_duration_micros": 3100,
	}, seriesOf(collr, "commit_type", "singleWriteShard"))
}

func TestCollector_CollectMemberStates(t *testing.T) {
	tests := map[string]struct {
		edit func(*documentReplSetMember)
		want map[string]float64
	}{
		"down": {
			edit: func(m *documentReplSetMember) {
				m.State = 8
				m.Health = 0
			},
			want: memberSeries("down", map[string]float64{
				"member_replication_lag": 4572,
				"member_health_down":     1,
				"peer_uptime":            192370,
				"peer_heartbeat_latency": 1359,
				"peer_ping_rtt":          0,
			}),
		},
		"state without a dimension": {
			edit: func(m *documentReplSetMember) { m.State = 42 },
			want: memberSeries("", map[string]float64{
				"member_replication_lag": 4572,
				"member_health_up":       1,
				"peer_uptime":            192370,
				"peer_heartbeat_latency": 1359,
				"peer_ping_rtt":          0,
			}),
		},
		"no heartbeat or ping yet": {
			edit: func(m *documentReplSetMember) {
				m.LastHeartbeatRecv = nil
				m.PingMs = nil
			},
			want: memberSeries("secondary", map[string]float64{
				"member_replication_lag": 4572,
				"member_health_up":       1,
				"peer_uptime":            192370,
				"peer_heartbeat_latency": math.NaN(),
				"peer_ping_rtt":          math.NaN(),
			}),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newMockReplicaSet()
			conn.editReplicaSet = func(s *documentReplSetStatus) { test.edit(&s.Members[1]) }
			collr := newTestCollector(t, conn)

			require.NoError(t, collectCycle(t.Context(), collr))

			assertSeries(t, test.want, seriesOf(collr, "repl_set_member", testSecondary))
		})
	}
}

// Server versions report some values under different names, and a server has no series for a value it does not report.
func TestCollector_CollectServerVersions(t *testing.T) {
	tests := map[string]struct {
		conn   *mockConn
		status []byte
		want   map[string]float64
		// wantNone are prefixes of series that must not exist.
		wantNone []string
	}{
		"6.0 mongod": {
			conn:   newMockStandalone(),
			status: dataVer6MongodServerStatus,
			want: map[string]float64{
				"documents_returned":         1699,
				"tickets_read_available":     128,
				"tickets_read_out":           0,
				"tickets_write_available":    128,
				"tickets_write_out":          0,
				"tcmalloc_central_cache":     406680,
				"tcmalloc_transfer_cache":    1179264,
				"tcmalloc_thread_cache":      2490832,
				"tcmalloc_pageheap_free":     13959168,
				"tcmalloc_pageheap_unmapped": 126976,
			},
			wantNone: []string{"tcmalloc_cpu_cache"},
		},
		"7.0 mongod": {
			conn:   newMockReplicaSet(),
			status: dataVer7MongodServerStatus,
			want: map[string]float64{
				"documents_returned":         324,
				"tickets_read_available":     14,
				"tickets_read_out":           0,
				"tickets_write_available":    14,
				"tickets_write_out":          0,
				"tcmalloc_central_cache":     348032,
				"tcmalloc_transfer_cache":    247872,
				"tcmalloc_thread_cache":      3682176,
				"tcmalloc_pageheap_free":     8536064,
				"tcmalloc_pageheap_unmapped": 4485120,
			},
			wantNone: []string{"tcmalloc_cpu_cache"},
		},
		"8.3 mongod": {
			conn:   newMockReplicaSet(),
			status: dataVer8MongodServerStatus,
			want: map[string]float64{
				"documents_returned":         203,
				"tickets_read_available":     14,
				"tickets_read_out":           0,
				"tickets_write_available":    14,
				"tickets_write_out":          0,
				"tcmalloc_central_cache":     589888,
				"tcmalloc_transfer_cache":    94848,
				"tcmalloc_thread_cache":      66128,
				"tcmalloc_cpu_cache_value":   12188400,
				"tcmalloc_pageheap_free":     13303808,
				"tcmalloc_pageheap_unmapped": 0,
			},
		},
		"6.0 mongos": {
			conn:     newMockMongos(),
			status:   dataVer6MongosServerStatus,
			want:     map[string]float64{"tcmalloc_central_cache": 736960},
			wantNone: []string{"documents_", "indexes_scanned", "tickets_", "wiredtiger_", "tcmalloc_cpu_cache"},
		},
		"8.3 mongos": {
			conn:   newMockMongos(),
			status: dataVer8MongosServerStatus,
			want: map[string]float64{
				"tcmalloc_central_cache":   355120,
				"tcmalloc_cpu_cache_value": 5220976,
			},
			wantNone: []string{"documents_", "indexes_scanned", "tickets_", "wiredtiger_"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.conn.status = test.status
			collr := newTestCollector(t, test.conn)

			require.NoError(t, collectCycle(t.Context(), collr))

			series := seriesOf(collr, "", "")
			assertSeriesContain(t, test.want, series)
			for name := range series {
				for _, prefix := range test.wantNone {
					assert.False(t, strings.HasPrefix(name, prefix), name)
				}
			}
		})
	}
}

// A section that the server never reported has no series. Once reported, it has gaps while it is missing.
func TestCollector_CollectOptionalSections(t *testing.T) {
	conn := newMockStandalone()
	conn.editStatus = withoutOptionalSections
	collr := newTestCollector(t, conn)

	require.NoError(t, collectCycle(t.Context(), collr))
	assert.NotContains(t, seriesOf(collr, "", ""), "latency_reads_ops")
	assert.NotContains(t, seriesOf(collr, "", ""), "network_slow_dns_value")
	assert.Empty(t, seriesOf(collr, "lock_type", "global"))

	conn.editStatus = nil
	require.NoError(t, collectCycle(t.Context(), collr))
	assertSeriesContain(t, map[string]float64{
		"latency_reads_ops":      5111,
		"network_slow_dns_value": 0,
	}, seriesOf(collr, "", ""))
	assert.Equal(t, float64(6), seriesOf(collr, "lock_type", "global")["lock_exclusive"])

	conn.editStatus = withoutOptionalSections
	require.NoError(t, collectCycle(t.Context(), collr))
	assertSeriesContain(t, map[string]float64{
		"latency_reads_ops":      math.NaN(),
		"network_slow_dns_value": math.NaN(),
	}, seriesOf(collr, "", ""))
	assert.True(t, math.IsNaN(seriesOf(collr, "lock_type", "global")["lock_exclusive"]))
}

func TestCollector_CollectAfterCheckReportedOptionalSections(t *testing.T) {
	conn := newMockStandalone()
	collr := newTestCollector(t, conn)
	require.NoError(t, collr.Check(t.Context()))

	conn.editStatus = withoutOptionalSections
	require.NoError(t, collectCycle(t.Context(), collr))

	assertSeriesContain(t, map[string]float64{
		"latency_reads_ops":      math.NaN(),
		"network_slow_dns_value": math.NaN(),
	}, seriesOf(collr, "", ""))
}

// A command that fails after serverStatus leaves gaps in its own charts and in those of the commands after it.
func TestCollector_CollectPartialFailure(t *testing.T) {
	tests := map[string]struct {
		conn     *mockConn
		failing  string
		wantGaps [][2]string // by label and value
	}{
		"one database of a replica set member": {
			conn:    newMockReplicaSet(),
			failing: "dbStats config",
			wantGaps: [][2]string{
				{"database", "config"},
				{"database", "local"},
				{"repl_set_member", testPrimary},
				{"repl_set_member", testSecondary},
			},
		},
		"shard nodes of a mongos": {
			conn:    newMockMongos(),
			failing: "shardNodes",
			wantGaps: [][2]string{
				{"shard_id", "shard0"},
				{"shard_id", "shard1"},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := newTestCollector(t, test.conn)
			require.NoError(t, collr.Check(t.Context()))

			test.conn.failing[test.failing] = true
			require.NoError(t, collectCycle(t.Context(), collr))

			server := seriesOf(collr, "", "")
			assert.False(t, math.IsNaN(server["operations_query"]))
			for name, value := range server {
				if strings.HasPrefix(name, "shard_") {
					assert.True(t, math.IsNaN(value), name)
				}
			}
			if test.conn.mongos {
				assert.Contains(t, server, "shard_nodes_aware")
				assert.Contains(t, server, "shard_databases_partitioned")
				assert.Contains(t, server, "shard_collections_partitioned")
			}
			assert.Equal(t, float64(3), seriesOf(collr, "database", "admin")["database_collections"])
			for _, entity := range test.wantGaps {
				series := seriesOf(collr, entity[0], entity[1])
				require.NotEmpty(t, series, entity)
				for name, value := range series {
					assert.True(t, math.IsNaN(value), "%v: %s", entity, name)
				}
			}
		})
	}
}

func TestCollector_CollectFailure(t *testing.T) {
	for _, method := range []string{"connect", "serverStatus"} {
		t.Run(method, func(t *testing.T) {
			conn := newMockStandalone()
			collr := newTestCollector(t, conn)

			conn.failing[method] = true
			require.ErrorContains(t, collectCycle(t.Context(), collr), method+" failed")
			assert.Empty(t, seriesOf(collr, "", ""))

			conn.failing[method] = false
			require.NoError(t, collectCycle(t.Context(), collr))
			assert.NotEmpty(t, seriesOf(collr, "", ""))
		})
	}

	t.Run("cancelled between commands", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		conn := newMockStandalone()
		conn.onDBStats = cancel
		collr := newTestCollector(t, conn)

		require.ErrorIs(t, collectCycle(ctx, collr), context.Canceled)
		assert.Empty(t, seriesOf(collr, "", ""))
	})
}

// Functions read the databases the selector matches. Without a selector they read all of them, while database
// statistics are not collected.
func TestCollector_DatabaseSelector(t *testing.T) {
	tests := map[string]struct {
		selector      matcher.SimpleExpr
		wantFunctions []string
		wantStats     []string
	}{
		"not set": {
			wantFunctions: []string{"one", "two"},
		},
		"excludes a database": {
			selector: matcher.SimpleExpr{
				Includes: []string{"* *"},
				Excludes: []string{"= one"},
			},
			wantFunctions: []string{"two"},
			wantStats:     []string{"two"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newMockStandalone()
			conn.databases = []string{"one", "two"}
			collr := New()
			collr.conn = conn
			collr.Databases = test.selector
			require.NoError(t, collr.Init(t.Context()))
			require.NoError(t, collectCycle(t.Context(), collr))

			names, err := funcDeps{collr}.ListDatabaseNames(t.Context())
			require.NoError(t, err)
			assert.Equal(t, test.wantFunctions, names)

			var stats []string
			for _, name := range conn.databases {
				if len(seriesOf(collr, "database", name)) > 0 {
					stats = append(stats, name)
				}
			}
			assert.Equal(t, test.wantStats, stats)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	assert.NotPanics(t, func() { New().Cleanup(t.Context()) })

	conn := newMockStandalone()
	collr := newTestCollector(t, conn)
	require.NoError(t, collr.Check(t.Context()))

	collr.Cleanup(t.Context())
	collr.Cleanup(t.Context())

	assert.Equal(t, 1, conn.closed)
}

// newTestCollector returns an initialized collector that monitors every database of conn.
func newTestCollector(t *testing.T, conn *mockConn) *Collector {
	t.Helper()
	collr := New()
	collr.conn = conn
	collr.Databases.Includes = []string{"* *"}
	require.NoError(t, collr.Init(t.Context()))
	return collr
}

func collectCycle(ctx context.Context, collr *Collector) error {
	store, _ := metrix.AsCycleManagedStore(collr.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := collr.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// seriesOf returns the series of the entity with the label key=value, or those of the server when key is empty.
func seriesOf(collr *Collector, key, value string) map[string]float64 {
	series := make(map[string]float64)
	reader := collr.MetricStore().Read(metrix.ReadFlatten())
	reader.ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
		for _, entity := range []string{"database", "repl_set_member", "shard_id", "lock_type", "commit_type"} {
			if got, ok := labels.Get(entity); ok {
				if entity == key && got == value {
					series[name] = v
				}
				return
			}
		}
		if key == "" {
			series[name] = v
		}
	})
	return series
}

// memberSeries adds to values the rest of the series every member has, as zeros, and its state.
func memberSeries(state string, values map[string]float64) map[string]float64 {
	series := map[string]float64{
		"member_health_up":   0,
		"member_health_down": 0,
	}
	for _, s := range memberStates {
		series["member_"+s.name] = 0
	}
	if state != "" {
		series["member_"+state] = 1
	}
	maps.Copy(series, values)
	return series
}

func withoutOptionalSections(s *documentServerStatus) {
	s.OpLatencies = nil
	s.Network.NumSlowDNSOperations = nil
	s.Locks = nil
}

// assertSeries compares maps that may hold gaps, which assert.Equal finds different from each other.
func assertSeries(t *testing.T, want, got map[string]float64, msgAndArgs ...any) {
	t.Helper()
	assert.True(t, maps.EqualFunc(want, got, sameValue), "want %v\ngot  %v\n%v", want, got, msgAndArgs)
}

func assertSeriesContain(t *testing.T, want, got map[string]float64) {
	t.Helper()
	for name, value := range want {
		if assert.Contains(t, got, name) {
			assert.True(t, sameValue(value, got[name]), "%s: want %v, got %v", name, value, got[name])
		}
	}
}

func sameValue(a, b float64) bool {
	return a == b || (math.IsNaN(a) && math.IsNaN(b))
}
