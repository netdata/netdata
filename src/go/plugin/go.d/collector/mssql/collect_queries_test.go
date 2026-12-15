// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_DatabaseLogCounters(t *testing.T) {
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"database", "counter", "value"}) }
	for name, tc := range map[string]struct {
		rows *sqlmock.Rows
		want map[string]float64
	}{
		"unordered": {
			rows: rows().
				AddRow("AppDB", "Log Shrinks", 2).
				AddRow("AppDB", "Log File(s) Used Size (KB)", 257).
				AddRow("AppDB", "Log Truncations", 3).
				AddRow("AppDB", "Log File(s) Size (KB)", 1024),
			want: map[string]float64{
				"database_log_size_used":    257 * 1024,
				"database_log_size_free":    767 * 1024,
				"database_log_percent_used": 2509,
				"database_log_shrinks":      2,
				"database_log_truncations":  3,
			},
		},
		"missing used": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Size (KB)", 1024).
				AddRow("AppDB", "Log Truncations", 3),
			want: map[string]float64{
				"database_log_truncations": 3,
			},
		},
		"clamp free": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Used Size (KB)", 150).
				AddRow("AppDB", "Log File(s) Size (KB)", 100),
			want: map[string]float64{
				"database_log_size_used":    150 * 1024,
				"database_log_size_free":    0,
				"database_log_percent_used": 15000,
			},
		},
		"invalid size": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Size (KB)", 0).
				AddRow("AppDB", "Log File(s) Used Size (KB)", 3),
			want: map[string]float64{},
		},
		"overflow": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Size (KB)", int64(1<<60)).
				AddRow("AppDB", "Log File(s) Used Size (KB)", 3),
			want: map[string]float64{},
		},
		"query failure": {},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			q := m.ExpectQuery(queryDatabaseLogCounters)
			if tc.rows == nil {
				q.WillReturnError(errors.New("access denied"))
			} else {
				q.WillReturnRows(tc.rows)
			}
			err := runCycle(t, c, t.Context(), c.collectDatabaseLogCounters)
			if tc.rows == nil {
				require.ErrorContains(t, err, "access denied")
				return
			}
			require.NoError(t, err)
			got := make(map[string]float64)
			c.MetricStore().Read().ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
				assert.Equal(t, map[string]string{"database": "AppDB"}, labels.CloneMap())
				got[metric] = value
			})
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCollector_AvailabilityGroups(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	reader := c.MetricStore().Read()
	ag := metrix.Labels{"ag_name": "TestAG"}
	database := metrix.Labels{"database": "AppDB"}
	replicaDB := metrix.Labels{"ag_name": "TestAG", "replica_server": "Node1", "database": "AppDB"}
	for _, tc := range []struct {
		labels metrix.Labels
		values map[string]float64
	}{
		{ag, map[string]float64{"ag_capture_threads": 41, "ag_redo_threads": 42, "ag_parallel_redo_threads": 43}},
		{database, map[string]float64{"ag_page_repair_successful": 22, "ag_page_repair_failed": 6}},
		{replicaDB, map[string]float64{"ag_db_log_send_queue_size": 1024, "ag_db_log_send_rate": 2048, "ag_db_redo_queue_size": 512,
			"ag_db_redo_rate": 4096, "ag_db_filestream_send_rate": 82, "ag_db_secondary_lag_seconds": 5}},
	} {
		for metric, want := range tc.values {
			v, ok := reader.Value(metric, tc.labels)
			require.True(t, ok, metric)
			assert.Equal(t, want, v, metric)
		}
	}
	for metric, tc := range map[string]struct {
		labels metrix.Labels
		active string
	}{
		"ag_sync_health_status":   {ag, "healthy"},
		"ag_recovery_status":      {ag, "primary_online"},
		"ag_db_sync_state":        {replicaDB, "synchronized"},
		"ag_db_suspension_status": {replicaDB, "active"},
		"ag_db_failover_status":   {replicaDB, "ready"},
		"ag_db_joined_state":      {replicaDB, "not_joined"},
		"ag_cluster_quorum_state": {nil, "normal"},
		"ag_cluster_member_state": {metrix.Labels{"cluster_member": "Node1"}, "up"},
	} {
		point, ok := reader.StateSet(metric, tc.labels)
		require.True(t, ok, metric)
		assert.True(t, point.States[tc.active], metric)
		for state, value := range point.States {
			assert.Equal(t, state == tc.active, value, metric)
		}
	}
}

func TestCollector_AGVersionsAndPartialResults(t *testing.T) {
	for version, query := range map[string]string{"12.0": queryAGDatabaseReplicasPre16, "14.0": queryAGDatabaseReplicas16} {
		t.Run(version, func(t *testing.T) {
			c, m := mockCollector(t)
			expectServer(m, version, 1)
			expectInstance(m)
			expectDatabases(m)
			m.ExpectQuery(queryJobs).WillReturnRows(jobRows())
			expectReplication(m)
			m.ExpectQuery(queryAGHealth).
				WillReturnRows(sqlmock.NewRows([]string{"ag", "health", "primary", "secondary"}).AddRow("ag", 2, 1, -1))
			m.ExpectQuery(queryAGReplicaStates).
				WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "availability", "failover", "role", "connected", "health"}).
					AddRow("ag", "A", "synchronous_commit", "automatic", 1, 1, 2).
					AddRow("ag", "B", "asynchronous_commit", "manual", 2, 0, -1))
			m.ExpectQuery(query).
				WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "database", "sync", "suspended", "send_queue", "send_rate", "redo_queue", "redo_rate", "filestream", "lag"}).
					AddRow("ag", "B", "db", 1, 0, 500, 700, 400, 900, 0, -1))
			m.ExpectQuery(queryAGCluster).WillReturnError(errors.New("WSFC unavailable"))
			m.ExpectQuery(queryAGClusterMembers).
				WillReturnRows(sqlmock.NewRows([]string{"member", "state", "votes"}).AddRow("A", 1, 1).AddRow("B", 0, 0))
			m.ExpectQuery(queryAGFailoverReadiness).WillReturnError(errors.New("no quorum"))
			m.ExpectQuery(queryAGAutoPageRepair).
				WillReturnRows(sqlmock.NewRows([]string{"database", "successful", "failed"}).AddRow("", 1, 0))
			require.NoError(t, collectCycle(t, c, t.Context()))
			reader := c.MetricStore().Read()
			db := metrix.Labels{"ag_name": "ag", "replica_server": "B", "database": "db"}
			v, ok := reader.Value("ag_db_redo_rate", db)
			require.True(t, ok)
			assert.Equal(t, 900.0, v)
			_, ok = reader.Value("ag_db_secondary_lag_seconds", db)
			assert.False(t, ok)
			_, ok = reader.MetricMeta("ag_page_repair_successful")
			assert.False(t, ok)
			for _, node := range []string{"A", "B"} {
				member := metrix.Labels{"cluster_member": node}
				state, ok := reader.StateSet("ag_cluster_member_state", member)
				require.True(t, ok)
				assert.Equal(t, node == "A", state.States["up"])
				labels := metrix.Labels{
					"ag_name":           "ag",
					"replica_server":    node,
					"availability_mode": "synchronous_commit",
					"failover_mode":     "automatic",
				}
				if node == "B" {
					labels["availability_mode"] = "asynchronous_commit"
					labels["failover_mode"] = "manual"
				}
				role, ok := reader.StateSet("ag_replica_role_state", labels)
				require.True(t, ok)
				assert.Equal(t, node == "A", role.States["primary"])
				assert.Equal(t, node == "B", role.States["secondary"])
				connected, ok := reader.StateSet("ag_replica_connected_state", labels)
				require.True(t, ok)
				assert.Equal(t, node == "A", connected.States["connected"])
			}
		})
	}
}

func TestCollector_AGFailureKeepsOtherMetrics(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	engine := newEngine(t, c)
	planMetrics(t, c, engine)
	for i := range 12 {
		expectInstance(m)
		expectDatabases(m)
		m.ExpectQuery(queryJobs).WillReturnError(errors.New("no inventory"))
		m.ExpectQuery(queryReplicationStatus).WillReturnError(errors.New("unavailable"))
		if i == 0 {
			m.ExpectQuery(queryAGHealth).
				WillReturnRows(sqlmock.NewRows([]string{"ag", "health", "primary", "secondary"}).AddRow("TestAG", 1, 0, -1))
			m.ExpectQuery(queryAGReplicaStates).WillReturnError(errors.New("replica timeout"))
		} else {
			m.ExpectQuery(queryAGHealth).WillReturnError(errors.New("unavailable"))
		}
		require.NoError(t, collectCycle(t, c, t.Context()))
		assert.Empty(t, removedIDs(planMetrics(t, c, engine)))
		_, ok := c.MetricStore().Read().Value("ag_capture_threads", metrix.Labels{"ag_name": "TestAG"})
		assert.False(t, ok)
		value, ok := c.MetricStore().Read().Value("user_connections", nil)
		require.True(t, ok)
		assert.Equal(t, 15.0, value)
	}
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.Empty(t, removedIDs(planMetrics(t, c, engine)))
	value, ok := c.MetricStore().Read().Value("ag_capture_threads", metrix.Labels{"ag_name": "TestAG"})
	require.True(t, ok)
	assert.Equal(t, 41.0, value)
}
