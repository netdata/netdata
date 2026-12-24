// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// An unreadable row is skipped, so this test calls every availability group query itself and compares
// the number of values with what the views have. It needs a server with Always On turned on.
// Without an availability group it still finds a query that fails.
func TestIntegration_AvailabilityGroups(t *testing.T) {
	c := New()
	c.DSN = getDSN(t)
	c.Timeout = confopt.Duration(10 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.NoError(t, c.Check(t.Context()))
	if !c.hadrEnabled {
		t.Skip("Always On is turned off")
	}

	mx := make(map[string]int64)
	assert.NoError(t, c.collectAGHealth(mx), "health")
	assert.NoError(t, c.collectAGReplicaStates(mx), "replicas")
	assert.NoError(t, c.collectAGDatabaseReplicas(mx), "databases")
	assert.NoError(t, c.collectAGClusterMembers(mx), "cluster members")
	assert.NoError(t, c.collectAGFailoverReadiness(mx), "failover readiness")
	assert.NoError(t, c.collectAGAutoPageRepair(mx), "page repair")
	if c.currentMajorVersion() >= 15 {
		assert.NoError(t, c.collectAGThreads(mx), "threads")
	}

	for suffix, countRows := range map[string]string{
		"_primary_recovery_online": "SELECT COUNT(*) FROM sys.dm_hadr_availability_group_states",
		"_role_primary":            "SELECT COUNT(*) FROM sys.dm_hadr_availability_replica_states",
		"_sync_state_synchronized": "SELECT COUNT(*) FROM sys.dm_hadr_database_replica_states",
		"_log_send_queue_size":     "SELECT COUNT(log_send_queue_size) FROM sys.dm_hadr_database_replica_states",
		"_failover_ready":          "SELECT COUNT(*) FROM sys.dm_hadr_database_replica_cluster_states",
		"_up":                      "SELECT COUNT(*) FROM sys.dm_hadr_cluster_members",
		"_quorum_votes":            "SELECT COUNT(number_of_quorum_votes) FROM sys.dm_hadr_cluster_members",
	} {
		var want int
		require.NoError(t, c.db.QueryRowContext(t.Context(), countRows).Scan(&want), suffix)
		got := 0
		for key := range mx {
			if strings.HasSuffix(key, suffix) {
				got++
			}
		}
		assert.Equal(t, want, got, suffix)
	}
}
