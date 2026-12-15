// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer6MongodServerStatus, _ = os.ReadFile("testdata/v6.0.3/mongod-serverStatus.json")
	dataVer6MongosServerStatus, _ = os.ReadFile("testdata/v6.0.3/mongos-serverStatus.json")
	dataVer6DbStats, _            = os.ReadFile("testdata/v6.0.3/dbStats.json")
	dataVer6ReplSetGetStatus, _   = os.ReadFile("testdata/v6.0.3/replSetGetStatus.json")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":             dataConfigJSON,
		"dataConfigYAML":             dataConfigYAML,
		"dataVer6MongodServerStatus": dataVer6MongodServerStatus,
		"dataVer6MongosServerStatus": dataVer6MongosServerStatus,
		"dataVer6DbStats":            dataVer6DbStats,
		"dataVer6ReplSetGetStatus":   dataVer6ReplSetGetStatus,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			wantFail: false,
			config:   New().Config,
		},
		"fails on empty URI": {
			wantFail: true,
			config: Config{
				URI: "",
			},
		},
		"fails on invalid database selector": {
			wantFail: true,
			config: Config{
				URI: "mongodb://localhost:27017",
				Databases: matcher.SimpleExpr{
					Includes: []string{"!@#"},
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())
	m := caseMongod()
	c := newTestCollector(t, m)
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	assert.True(t, m.closeCalled)
	m.closeCalled = false
	c.Cleanup(t.Context())
	assert.False(t, m.closeCalled)
}

func newTestCollector(t *testing.T, m *mockMongoClient) *Collector {
	t.Helper()
	c := prepareMongo()
	c.conn = m
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func TestCollector_Check(t *testing.T) {
	for name, m := range map[string]*mockMongoClient{
		"connection":        {errOnInitClient: true},
		"server":            {errOnServerStatus: true},
		"list databases":    {errOnListDatabaseNames: true},
		"database":          {errOnDbStats: true},
		"replica status":    {replicaSet: true, errOnReplSetGetStatus: true},
		"shard nodes":       {mongos: true, errOnShardNodes: true},
		"shard databases":   {mongos: true, errOnShardDatabasesPartitioning: true},
		"shard collections": {mongos: true, errOnShardCollectionsPartitioning: true},
		"shard chunks":      {mongos: true, errOnShardChunks: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, m)
			require.Error(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, m := range map[string]*mockMongoClient{"standalone": caseMongod(), "replica set": caseMongodReplicaSet(), "mongos": caseMongos()} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, m)
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			require.NoError(t, collectCycle(t.Context(), c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			assert.Equal(t, map[string]float64{
				"database_collections": 3, "database_indexes": 4, "database_views": 0, "database_documents": 5,
				"database_data_size": 796, "database_index_size": 81920, "database_storage_size": 61440,
			}, measurements(c, "database", "admin"))
			if m.mongos {
				assertSamples(t, c, map[string]float64{
					"operations_command": 227283, "connections_active": 5, "network_bytes_out": 247343709,
					"memory_page_faults": 526, "shard_nodes_aware": 1, "shard_collections_partitioned": 1,
					"txn_prepared": math.NaN(), "txn_total_prepared": math.NaN(), "txn_total_started": 0,
				})
				assert.Equal(t, map[string]float64{"shard_chunks": 1}, measurements(c, "shard_id", "shard1"))
				return
			}
			assertSamples(t, c, map[string]float64{
				"operations_command": 125531, "operations_query": 76, "documents_returned": 1699, "indexes_scanned": 61,
				"documents_scanned": 1760, "latency_reads_ops": 5111, "latency_reads_micros": 1009868,
				"memory_resident": 185 << 20, "memory_virtual": 2883 << 20, "connections_current": 19,
				"connections_created": 77, "asserts_user": 246, "network_bytes_in": 38851356,
				"network_requests": 130530, "cursors_opened_total": 1, "wiredtiger_cache_dirty": 456446,
				"wiredtiger_pages_written": 3177, "tcmalloc_allocated": 109050648, "txn_prepared": 0,
			})
			assert.Equal(t, map[string]float64{
				"lock_shared": 0, "lock_exclusive": 6, "lock_intent_shared": 437905, "lock_intent_exclusive": 174228,
			}, measurements(c, "lock_type", "global"))
			primary := measurements(c, "repl_set_member", "mongodb-primary:27017")
			if !m.replicaSet {
				assert.Empty(t, primary)
				return
			}
			assert.Equal(t, float64(1), primary["member_primary"])
			assert.NotContains(t, primary, "peer_uptime")
			assert.NotContains(t, primary, "peer_ping_rtt")
			assert.NotContains(t, primary, "peer_heartbeat_latency")
			peer := measurements(c, "repl_set_member", "mongodb-secondary:27017")
			assert.Equal(t, float64(1), peer["member_secondary"])
			assert.Equal(t, float64(1), peer["member_health_up"])
			assert.Equal(t, float64(4572), peer["member_replication_lag"])
			assert.Equal(t, float64(1359), peer["peer_heartbeat_latency"])
			assert.Equal(t, float64(192370), peer["peer_uptime"])
			require.Contains(t, peer, "peer_ping_rtt")
			assert.Zero(t, peer["peer_ping_rtt"])
		})
	}
}

func measurements(c *Collector, key, value string) map[string]float64 {
	out := map[string]float64{}
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
		if label, ok := labels.Get(key); ok && label == value {
			out[name] = v
		}
	})
	return out
}

func assertSamples(t *testing.T, c *Collector, want map[string]float64) {
	t.Helper()
	got := map[string]float64{}
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, v float64) {
		if _, ok := want[name]; ok {
			got[name] = v
		}
	})
	for name, v := range want {
		require.Contains(t, got, name)
		if math.IsNaN(v) {
			assert.True(t, math.IsNaN(got[name]), name)
		} else {
			assert.Equal(t, v, got[name], name)
		}
	}
}

func TestCollector_Abort(t *testing.T) {
	for name, m := range map[string]*mockMongoClient{
		"connection": {errOnInitClient: true}, "status": {errOnServerStatus: true}, "cancelled during dbStats": {errOnDbStats: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if m.errOnDbStats {
				ctx, m.cancel = context.WithCancel(ctx)
				defer m.cancel()
			}
			c := newTestCollector(t, m)
			err := collectCycle(ctx, c)
			require.Error(t, err)
			if m.cancel != nil {
				require.ErrorIs(t, err, context.Canceled)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			m.cancel = nil
			m.errOnInitClient = false
			m.errOnServerStatus = false
			m.errOnDbStats = false
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_PartialDatabaseRead(t *testing.T) {
	m := caseMongodReplicaSet()
	c := newTestCollector(t, m)
	require.NoError(t, c.Check(t.Context()))
	m.failDB = "config"
	m.skipOptional = true
	require.NoError(t, collectCycle(t.Context(), c))
	assertSamples(
		t,
		c,
		map[string]float64{
			"operations_query":            76,
			"latency_reads_ops":           math.NaN(),
			"network_slow_dns_operations": math.NaN(),
		},
	)
	assert.Equal(t, float64(3), measurements(c, "database", "admin")["database_collections"])
	for _, db := range []string{"config", "local"} {
		assert.True(t, math.IsNaN(measurements(c, "database", db)["database_collections"]))
	}
	assert.True(t, math.IsNaN(measurements(c, "repl_set_member", "mongodb-primary:27017")["member_primary"]))
	m.failDB = ""
	m.skipOptional = false
	m.noPing = true
	require.NoError(t, collectCycle(t.Context(), c))
	assertSamples(t, c, map[string]float64{"latency_reads_ops": 5111, "network_slow_dns_operations": 0})
	peer := measurements(c, "repl_set_member", "mongodb-secondary:27017")
	assert.True(t, math.IsNaN(peer["peer_ping_rtt"]))
	assert.True(t, math.IsNaN(peer["peer_heartbeat_latency"]))
	assert.Equal(t, float64(1), peer["member_secondary"])
}

func TestCollector_CommitTypes(t *testing.T) {
	m := caseMongos()
	m.changeStatus = func(s *documentServerStatus) {
		s.Transactions.CommitTypes.SingleWriteShard = documentTransactionsCommitType{
			Initiated:                12,
			Successful:               7,
			SuccessfulDurationMicros: 3100,
		}
	}
	c := newTestCollector(t, m)
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(
		t,
		map[string]float64{"commit_success": 7, "commit_fail": 5, "commit_duration_micros": 3100},
		measurements(c, "commit_type", "singleWriteShard"),
	)
	assert.Equal(
		t,
		map[string]float64{"commit_success": 0, "commit_fail": 0, "commit_duration_micros": 0},
		measurements(c, "commit_type", "singleShard"),
	)
}

func TestCollector_UnrecognizedMemberState(t *testing.T) {
	m := caseMongodReplicaSet()
	m.changeMembers = func(members []documentReplSetMember) {
		members[1].State = 42
		members[1].Health = 0
	}
	c := newTestCollector(t, m)
	require.NoError(t, collectCycle(t.Context(), c))
	peer := measurements(c, "repl_set_member", "mongodb-secondary:27017")
	assert.Equal(t, float64(1), peer["member_health_down"])
	assert.Zero(t, peer["member_health_up"])
	for name, v := range peer {
		if strings.HasPrefix(name, "member_") && name != "member_health_down" && name != "member_replication_lag" {
			assert.Zero(t, v, name)
		}
	}
}

func TestCollector_DatabaseSelection(t *testing.T) {
	for name, tc := range map[string]struct {
		selector  matcher.SimpleExpr
		want      []string
		wantStats bool
	}{
		"no selector skips stats only": {want: []string{"one", "two"}},
		"explicit selection applies to stats and queries": {
			selector: matcher.SimpleExpr{Includes: []string{"* *"}, Excludes: []string{"* one"}},
			want:     []string{"two"}, wantStats: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.conn = &mockMongoClient{names: []string{"one", "two"}, errOnDbStats: !tc.wantStats}
			c.Databases = tc.selector
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(context.Background()) })
			require.NoError(t, c.Check(t.Context()))
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Empty(t, measurements(c, "database", "one"))
			assert.Equal(t, tc.wantStats, len(measurements(c, "database", "two")) > 0)
			names, err := (funcDeps{c}).ListDatabaseNames(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tc.want, names)
		})
	}
}

func prepareMongo() *Collector {
	collr := New()
	collr.Databases = matcher.SimpleExpr{Includes: []string{"* *"}}
	return collr
}

func caseMongodReplicaSet() *mockMongoClient {
	return &mockMongoClient{replicaSet: true}
}

func caseMongod() *mockMongoClient {
	return &mockMongoClient{}
}

func caseMongos() *mockMongoClient {
	return &mockMongoClient{mongos: true}
}

type mockMongoClient struct {
	names         []string
	failDB        string
	skipOptional  bool
	changeStatus  func(*documentServerStatus)
	changeMembers func([]documentReplSetMember)
	noMembers     bool
	noShards      bool
	noPing        bool

	cancel context.CancelFunc

	replicaSet                        bool
	mongos                            bool
	errOnServerStatus                 bool
	errOnListDatabaseNames            bool
	errOnDbStats                      bool
	errOnReplSetGetStatus             bool
	errOnShardNodes                   bool
	errOnShardDatabasesPartitioning   bool
	errOnShardCollectionsPartitioning bool
	errOnShardChunks                  bool
	errOnInitClient                   bool
	clientInited                      bool
	closeCalled                       bool
}

func (m *mockMongoClient) serverStatus(context.Context) (*documentServerStatus, error) {
	if !m.clientInited {
		return nil, errors.New("mock.serverStatus() error: mongo client not inited")
	}
	if m.errOnServerStatus {
		return nil, errors.New("mock.serverStatus() error")
	}

	data := dataVer6MongodServerStatus
	if m.mongos {
		data = dataVer6MongosServerStatus
	}

	var s documentServerStatus
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}

	if !m.replicaSet {
		s.Repl = nil
	}
	if m.changeStatus != nil {
		m.changeStatus(&s)
	}
	if m.skipOptional {
		s.OpLatencies = nil
		s.Network.NumSlowDNSOperations = nil
		s.Locks = nil
	}
	return &s, nil
}

func (m *mockMongoClient) listDatabaseNames(context.Context) ([]string, error) {
	if !m.clientInited {
		return nil, errors.New("mock.listDatabaseNames() error: mongo client not inited")
	}
	if m.errOnListDatabaseNames {
		return nil, errors.New("mock.listDatabaseNames() error")
	}
	if m.names != nil {
		return slices.Clone(m.names), nil
	}
	return []string{"admin", "config", "local"}, nil
}

func (m *mockMongoClient) dbStats(_ context.Context, name string) (*documentDBStats, error) {
	if !m.clientInited {
		return nil, errors.New("mock.dbStats() error: mongo client not inited")
	}
	if m.cancel != nil {
		m.cancel()
	}
	if m.errOnDbStats || name == m.failDB {
		return nil, errors.New("mock.dbStats() error")
	}

	var s documentDBStats
	if err := json.Unmarshal(dataVer6DbStats, &s); err != nil {
		return nil, err
	}

	return &s, nil
}

func (m *mockMongoClient) replSetGetStatus(context.Context) (*documentReplSetStatus, error) {
	if !m.clientInited {
		return nil, errors.New("mock.replSetGetStatus() error: mongo client not inited")
	}
	if m.mongos {
		return nil, errors.New("mock.replSetGetStatus() error: shouldn't be called for mongos")
	}
	if !m.replicaSet {
		return nil, errors.New("mock.replSetGetStatus() error: should be called for replica set")
	}
	if m.errOnReplSetGetStatus {
		return nil, errors.New("mock.replSetGetStatus() error")
	}

	var s documentReplSetStatus
	if err := json.Unmarshal(dataVer6ReplSetGetStatus, &s); err != nil {
		return nil, err
	}

	if m.changeMembers != nil {
		m.changeMembers(s.Members)
	}
	if m.noMembers {
		s.Members = nil
	}
	if m.noPing && len(s.Members) > 1 {
		s.Members[1].PingMs = nil
		s.Members[1].LastHeartbeatRecv = nil
	}
	return &s, nil
}

func (m *mockMongoClient) shardNodes(context.Context) (*documentShardNodesResult, error) {
	if !m.clientInited {
		return nil, errors.New("mock.shardNodes() error: mongo client not inited")
	}
	if m.replicaSet {
		return nil, errors.New("mock.replSetGetStatus() error: shouldn't be called for replica set")
	}
	if !m.mongos {
		return nil, errors.New("mock.shardNodes() error: should be called for mongos")
	}
	if m.errOnShardNodes {
		return nil, errors.New("mock.shardNodes() error")
	}

	return &documentShardNodesResult{
		ShardAware:   1,
		ShardUnaware: 1,
	}, nil
}

func (m *mockMongoClient) shardDatabasesPartitioning(context.Context) (*documentPartitionedResult, error) {
	if !m.clientInited {
		return nil, errors.New("mock.shardDatabasesPartitioning() error: mongo client not inited")
	}
	if m.replicaSet {
		return nil, errors.New("mock.shardDatabasesPartitioning() error: shouldn't be called for replica set")
	}
	if !m.mongos {
		return nil, errors.New("mock.shardDatabasesPartitioning() error: should be called for mongos")
	}
	if m.errOnShardDatabasesPartitioning {
		return nil, errors.New("mock.shardDatabasesPartitioning() error")
	}

	return &documentPartitionedResult{
		Partitioned:   1,
		UnPartitioned: 1,
	}, nil
}

func (m *mockMongoClient) shardCollectionsPartitioning(context.Context) (*documentPartitionedResult, error) {
	if !m.clientInited {
		return nil, errors.New("mock.shardCollectionsPartitioning() error: mongo client not inited")
	}
	if m.replicaSet {
		return nil, errors.New("mock.shardCollectionsPartitioning() error: shouldn't be called for replica set")
	}
	if !m.mongos {
		return nil, errors.New("mock.shardCollectionsPartitioning() error: should be called for mongos")
	}
	if m.errOnShardCollectionsPartitioning {
		return nil, errors.New("mock.shardCollectionsPartitioning() error")
	}

	return &documentPartitionedResult{
		Partitioned:   1,
		UnPartitioned: 1,
	}, nil
}

func (m *mockMongoClient) shardChunks(context.Context) ([]documentShardChunks, error) {
	if !m.clientInited {
		return nil, errors.New("mock.shardChunks() error: mongo client not inited")
	}
	if m.replicaSet {
		return nil, errors.New("mock.shardChunks() error: shouldn't be called for replica set")
	}
	if !m.mongos {
		return nil, errors.New("mock.shardChunks() error: should be called for mongos")
	}
	if m.errOnShardChunks {
		return nil, errors.New("mock.shardChunks() error")
	}

	if m.noShards {
		return nil, nil
	}
	return []documentShardChunks{{Shard: "shard0", Chunks: 1}, {Shard: "shard1", Chunks: 1}}, nil
}

func (m *mockMongoClient) database(string) *mongo.Database { return nil }

func (m *mockMongoClient) initClient(_ context.Context, _ string, _ time.Duration) error {
	if m.errOnInitClient {
		return errors.New("mock.initClient() error")
	}
	m.clientInited = true
	return nil
}

func (m *mockMongoClient) close(context.Context) error {
	if m.clientInited {
		m.closeCalled = true
		m.clientInited = false
	}
	return nil
}
