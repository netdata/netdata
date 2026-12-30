// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_AvailabilityGroups(t *testing.T) {
	c, m := mockCollector(t)
	expectAllMetrics(m)

	require.NoError(t, collectCycle(t, c, t.Context()))

	reader := c.MetricStore().Read()
	group := metrix.Labels{
		"ag_name": "TestAG",
	}
	database := metrix.Labels{
		"database": "AppDB",
	}
	member := metrix.Labels{
		"cluster_member": "Node1",
	}
	replica := metrix.Labels{
		"ag_name":           "TestAG",
		"replica_server":    "Node1",
		"availability_mode": "synchronous_commit",
		"failover_mode":     "automatic",
	}
	replicaDatabase := metrix.Labels{
		"ag_name":        "TestAG",
		"replica_server": "Node1",
		"database":       "AppDB",
	}

	for metric, test := range map[string]struct {
		labels metrix.Labels
		want   float64
	}{
		"ag_capture_threads":             {group, 41},
		"ag_redo_threads":                {group, 42},
		"ag_parallel_redo_threads":       {group, 43},
		"ag_page_repair_successful":      {database, 22},
		"ag_page_repair_failed":          {database, 6},
		"ag_cluster_member_quorum_votes": {member, 2},
		"ag_db_log_send_queue_size":      {replicaDatabase, 1024},
		"ag_db_log_send_rate":            {replicaDatabase, 2048},
		"ag_db_redo_queue_size":          {replicaDatabase, 512},
		"ag_db_redo_rate":                {replicaDatabase, 4096},
		"ag_db_filestream_send_rate":     {replicaDatabase, 82},
		"ag_db_secondary_lag_seconds":    {replicaDatabase, 5},
	} {
		value, ok := reader.Value(metric, test.labels)
		require.True(t, ok, metric)
		assert.Equal(t, test.want, value, metric)
	}

	for metric, test := range map[string]struct {
		labels metrix.Labels
		want   string
	}{
		"ag_sync_health_status":         {group, "healthy"},
		"ag_recovery_status":            {group, "primary_online"},
		"ag_replica_role_state":         {replica, "primary"},
		"ag_replica_connected_state":    {replica, "connected"},
		"ag_replica_sync_health_status": {replica, "healthy"},
		"ag_db_sync_state":              {replicaDatabase, "synchronized"},
		"ag_db_suspension_status":       {replicaDatabase, "active"},
		"ag_db_failover_status":         {replicaDatabase, "ready"},
		"ag_db_joined_state":            {replicaDatabase, "not_joined"},
		"ag_cluster_quorum_state":       {nil, "normal"},
		"ag_cluster_member_state":       {member, "up"},
	} {
		assert.Equal(t, []string{test.want}, activeStates(t, reader, metric, test.labels), metric)
	}
}

func activeStates(t *testing.T, reader metrix.Reader, metric string, labels metrix.Labels) []string {
	t.Helper()
	point, ok := reader.StateSet(metric, labels)
	require.True(t, ok, metric)
	var active []string
	for state, on := range point.States {
		if on {
			active = append(active, state)
		}
	}
	return active
}

// The primary of a cluster without quorum, while a secondary is stopped: the optional views fail, and
// SQL Server does not report some values. The rows are those of a real server.
func TestCollector_AvailabilityGroupPartialData(t *testing.T) {
	for version, databasesQuery := range map[string]string{
		"12.0": queryAGDatabasesPre2016,
		"13.0": queryAGDatabases2016,
		"14.0": queryAGDatabases2016,
	} {
		t.Run(version, func(t *testing.T) {
			c, m := mockCollector(t)
			expectRequiredOn(m, sqlServer{version: version, started: serverStart, hadr: true})
			expectOptional(m)
			expectJobInventory(m).WillReturnRows(jobRows())
			expectReplication(m)
			m.ExpectQuery(queryAGHealth).WillReturnRows(agHealthRows().AddRow("ag", 2, 1, -1))
			m.ExpectQuery(queryAGReplicas).WillReturnRows(agReplicaRows().
				AddRow("ag", "A", "synchronous_commit", "automatic", 1, 1, 2).
				AddRow("ag", "B", "asynchronous_commit", "manual", 2, 0, -1))
			m.ExpectQuery(databasesQuery).WillReturnRows(agDatabaseRows().
				AddRow("ag", "A", "db", 2, 0, nil, nil, nil, nil, nil, nil).
				AddRow("ag", "B", "db", 0, 0, nil, 700, 400, 900, 0, nil))
			m.ExpectQuery(queryAGCluster).WillReturnError(errors.New("cluster unavailable"))
			m.ExpectQuery(queryAGClusterMembers).
				WillReturnRows(clusterMemberRows().AddRow("A", 1, 1).AddRow("B", 0, nil))
			m.ExpectQuery(queryAGFailoverReadiness).WillReturnError(errors.New("no quorum"))
			m.ExpectQuery(queryAGPageRepair).WillReturnRows(pageRepairRows().AddRow("", 1, 0))
			expectLocks(m)

			// The threads view needs SQL Server 2019, so no version here queries it.
			require.NoError(t, collectCycle(t, c, t.Context()))

			reader := c.MetricStore().Read()
			database := metrix.Labels{
				"ag_name":        "ag",
				"replica_server": "B",
				"database":       "db",
			}
			redoRate, ok := reader.Value("ag_db_redo_rate", database)
			require.True(t, ok)
			assert.Equal(t, 900.0, redoRate)
			assert.Equal(t, []string{"not_synchronizing"}, activeStates(t, reader, "ag_db_sync_state", database))
			for _, metric := range []string{"ag_db_log_send_queue_size", "ag_db_secondary_lag_seconds"} {
				_, ok = reader.Value(metric, database)
				assert.False(t, ok, metric)
			}
			ownDatabase := metrix.Labels{
				"ag_name":        "ag",
				"replica_server": "A",
				"database":       "db",
			}
			assert.Equal(t, []string{"synchronized"}, activeStates(t, reader, "ag_db_sync_state", ownDatabase))
			_, ok = reader.Value("ag_db_redo_rate", ownDatabase)
			assert.False(t, ok, "the primary does not redo its own log")
			_, ok = reader.MetricMeta("ag_page_repair_successful")
			assert.False(t, ok, "repairs of an unknown database have no chart")

			primary := metrix.Labels{
				"ag_name":           "ag",
				"replica_server":    "A",
				"availability_mode": "synchronous_commit",
				"failover_mode":     "automatic",
			}
			secondary := metrix.Labels{
				"ag_name":           "ag",
				"replica_server":    "B",
				"availability_mode": "asynchronous_commit",
				"failover_mode":     "manual",
			}
			assert.Equal(t, []string{"primary"}, activeStates(t, reader, "ag_replica_role_state", primary))
			assert.Equal(t, []string{"secondary"}, activeStates(t, reader, "ag_replica_role_state", secondary))
			assert.Equal(t, []string{"connected"}, activeStates(t, reader, "ag_replica_connected_state", primary))
			assert.Equal(t, []string{"disconnected"}, activeStates(t, reader, "ag_replica_connected_state", secondary))
			assert.Empty(t, activeStates(t, reader, "ag_replica_sync_health_status", secondary))
			for member, want := range map[string]string{"A": "up", "B": "down"} {
				labels := metrix.Labels{
					"cluster_member": member,
				}
				assert.Equal(t, []string{want}, activeStates(t, reader, "ag_cluster_member_state", labels))
				_, ok = reader.Value("ag_cluster_member_quorum_votes", labels)
				assert.Equal(t, member == "A", ok, "votes of "+member)
			}
		})
	}
}

func TestCollector_AvailabilityGroupFailureKeepsOtherMetrics(t *testing.T) {
	c, m := mockCollector(t)
	engine := collecttest.NewChartEngine(t, c)
	expectAllMetrics(m)
	collecttest.CollectPlan(t, c, engine)

	expectRequiredOn(m, agReplica)
	expectOptional(m)
	expectJobInventory(m).WillReturnError(errors.New("unavailable"))
	m.ExpectQuery(queryReplicationAccess).WillReturnError(errors.New("unavailable"))
	m.ExpectQuery(queryAGHealth).WillReturnRows(agHealthRows().AddRow("TestAG", 1, 0, -1))
	m.ExpectQuery(queryAGReplicas).WillReturnError(errors.New("denied"))
	for name, expect := range availabilityGroupQueries {
		if name != "availability groups" {
			expect(m)
		}
	}
	expectLocks(m)

	assert.Empty(t, removedCharts(collecttest.CollectPlan(t, c, engine)))
	reader := c.MetricStore().Read()
	_, ok := reader.Value("ag_db_log_send_queue_size", metrix.Labels{
		"ag_name":        "TestAG",
		"replica_server": "Node1",
		"database":       "AppDB",
	})
	assert.False(t, ok)
	value, ok := reader.Value("ag_capture_threads", metrix.Labels{
		"ag_name": "TestAG",
	})
	require.True(t, ok)
	assert.Equal(t, 41.0, value)
	value, ok = reader.Value("user_connections", nil)
	require.True(t, ok)
	assert.Equal(t, 15.0, value)
}
