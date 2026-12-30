// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// A failed query or an unreadable row only leaves a gap, so this test calls every query itself and
// compares the number of values with what the views have. It needs a server with Always On turned on.
// Without an availability group it still finds a query that fails.
func TestIntegration_AvailabilityGroups(t *testing.T) {
	db := openAdmin(t)
	c := New()
	c.DSN = getDSN(t)
	c.Timeout = confopt.Duration(10 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.NoError(t, c.Check(t.Context()))

	collectors := map[string]func(context.Context) error{
		"health":             c.collectAGHealth,
		"replicas":           c.collectAGReplicas,
		"databases":          c.collectAGDatabases,
		"cluster":            c.collectAGCluster,
		"cluster members":    c.collectAGClusterMembers,
		"failover readiness": c.collectAGFailoverReadiness,
		"page repair":        c.collectAGPageRepair,
	}
	require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
		if err := c.connectToServer(ctx); err != nil {
			return err
		}
		defer c.disconnect()
		if !c.hadrEnabled {
			t.Skip("Always On is turned off")
		}
		if c.currentServerInfo().MajorVersion >= majorVersion2019 {
			collectors["threads"] = c.collectAGThreads
		}
		for name, collect := range collectors {
			err := collect(ctx)
			if name == "cluster" && errors.Is(err, sql.ErrNoRows) {
				continue // the node has no quorum
			}
			assert.NoError(t, err, name)
		}
		return nil
	}))

	// SQL Server may not report a state. Such a row has no active state and does not count. A role or
	// connection that is not reported counts, because the charts have the state "unknown" for it.
	for metric, countRows := range map[string]string{
		"ag_sync_health_status": "SELECT COUNT(synchronization_health) FROM sys.dm_hadr_availability_group_states",
		"ag_recovery_status": "SELECT COUNT(COALESCE(primary_recovery_health, secondary_recovery_health)) " +
			"FROM sys.dm_hadr_availability_group_states",
		"ag_replica_role_state":      "SELECT COUNT(*) FROM sys.dm_hadr_availability_replica_states",
		"ag_replica_connected_state": "SELECT COUNT(*) FROM sys.dm_hadr_availability_replica_states",
		"ag_db_sync_state":           "SELECT COUNT(synchronization_state) FROM sys.dm_hadr_database_replica_states",
		"ag_db_log_send_queue_size":  "SELECT COUNT(log_send_queue_size) FROM sys.dm_hadr_database_replica_states",
		"ag_db_failover_status":      "SELECT COUNT(*) FROM sys.dm_hadr_database_replica_cluster_states",
		"ag_cluster_quorum_state":    "SELECT COUNT(*) FROM sys.dm_hadr_cluster",
		"ag_cluster_member_state":    "SELECT COUNT(*) FROM sys.dm_hadr_cluster_members",
	} {
		var want int
		require.NoError(t, db.QueryRowContext(t.Context(), countRows).Scan(&want), metric)
		got := 0
		reader := c.MetricStore().Read(metrix.ReadFlatten())
		reader.ForEachByName(metric, func(labels metrix.LabelView, value float64) {
			// A state metric has one series for each state. Only the active one counts.
			if _, isState := labels.Get(metric); !isState || value == 1 {
				got++
			}
		})
		assert.Equal(t, want, got, metric)
	}
}
