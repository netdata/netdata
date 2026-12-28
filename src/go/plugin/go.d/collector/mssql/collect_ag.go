// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// detectAvailabilityGroups asks the instance once whether Always On is enabled.
func (c *Collector) detectAvailabilityGroups(ctx context.Context) error {
	if c.hadrChecked {
		return nil
	}

	var enabled sql.NullInt64 // NULL on editions without Always On
	if err := c.queryRow(ctx, queryHadrEnabled, "Always On status", &enabled); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.Debugf("availability group metrics are disabled: %v", err)
	}

	c.hadrChecked = true
	c.hadrEnabled = enabled.Int64 == 1
	c.Debugf("Always On availability groups enabled: %t", c.hadrEnabled)
	return nil
}

func (c *Collector) collectAvailabilityGroups(ctx context.Context) {
	if err := runInOrder(ctx, c.collectAGHealth, c.collectAGReplicas, c.collectAGDatabases); err != nil {
		c.Limit("mssql:ag-metrics", 1, time.Hour).Warningf("AG metrics collection failed: %v", err)
		return
	}

	// These views depend on the failover cluster and its quorum, so each one may fail alone.
	optional := []func(context.Context) error{
		c.collectAGCluster,
		c.collectAGClusterMembers,
		c.collectAGFailoverReadiness,
		c.collectAGPageRepair,
	}
	if c.currentServerInfo().MajorVersion >= majorVersion2019 {
		optional = append(optional, c.collectAGThreads)
	}
	for _, collect := range optional {
		if err := collect(ctx); err != nil {
			c.Debugf("some AG metrics are unavailable: %v", err)
		}
	}
}

func (c *Collector) collectAGHealth(ctx context.Context) error {
	m := &c.metrics.ag
	return c.queryRows(ctx, queryAGHealth, "AG health", func(rows *sql.Rows) error {
		var group string
		var syncHealth, primaryRecovery, secondaryRecovery int64
		if err := rows.Scan(&group, &syncHealth, &primaryRecovery, &secondaryRecovery); err != nil {
			return err
		}

		labels := c.metrics.agLabels(group)
		m.syncHealth.ObserveStateSet(agSyncHealthStates.point(syncHealth), labels)
		// A replica knows only the recovery health of its own role; the other one is -1.
		m.recovery.ObserveStateSet(metrix.StateSetPoint{
			States: map[string]bool{
				"primary_online":        primaryRecovery == 1,
				"primary_in_progress":   primaryRecovery == 0,
				"secondary_online":      secondaryRecovery == 1,
				"secondary_in_progress": secondaryRecovery == 0,
			},
		}, labels)
		return nil
	})
}

func (c *Collector) collectAGReplicas(ctx context.Context) error {
	m := &c.metrics.ag
	return c.queryRows(ctx, queryAGReplicas, "AG replica states", func(rows *sql.Rows) error {
		var group, replica, availabilityMode, failoverMode string
		var role, connected, syncHealth int64
		err := rows.Scan(&group, &replica, &availabilityMode, &failoverMode, &role, &connected, &syncHealth)
		if err != nil {
			return err
		}

		labels := c.metrics.agReplicaLabels(group, replica, availabilityMode, failoverMode)
		m.replicaRole.ObserveStateSet(agReplicaRoles.point(role), labels)
		m.replicaConnected.ObserveStateSet(agReplicaConnStates.point(connected), labels)
		m.replicaSyncHealth.ObserveStateSet(agSyncHealthStates.point(syncHealth), labels)
		return nil
	})
}

// collectAGDatabases leaves a gap for a value that SQL Server does not report. The primary has no queue,
// rate or lag of its own, and the send queue of a stopped or suspended replica is unknown, not empty.
func (c *Collector) collectAGDatabases(ctx context.Context) error {
	query := queryAGDatabasesPre2016
	if c.currentServerInfo().MajorVersion >= majorVersion2016 {
		query = queryAGDatabases2016
	}

	m := &c.metrics.ag
	return c.queryRows(ctx, query, "AG database replicas", func(rows *sql.Rows) error {
		var group, replica, database string
		var syncState, suspended int64
		var sendQueue, sendRate, redoQueue, redoRate, filestreamRate sql.NullInt64 // bytes and bytes/s
		var secondaryLag sql.NullInt64                                             // seconds
		err := rows.Scan(
			&group, &replica, &database,
			&syncState, &suspended,
			&sendQueue, &sendRate, &redoQueue, &redoRate, &filestreamRate,
			&secondaryLag,
		)
		if err != nil {
			return err
		}
		if strings.TrimSpace(database) == "" {
			return nil
		}

		labels := c.metrics.agDatabaseLabels(group, replica, database)
		m.databaseSync.ObserveStateSet(agDatabaseSyncStates.point(syncState), labels)
		m.databaseSuspension.ObserveStateSet(agSuspensionStates.point(suspended), labels)
		observeReported(m.databaseLogSendQueue, sendQueue, labels)
		observeReported(m.databaseLogSendRate, sendRate, labels)
		observeReported(m.databaseRedoQueue, redoQueue, labels)
		observeReported(m.databaseRedoRate, redoRate, labels)
		observeReported(m.databaseFilestreamSendRate, filestreamRate, labels)
		observeReported(m.databaseSecondaryLag, secondaryLag, labels)
		return nil
	})
}

func observeReported(gauge metrix.SnapshotGauge, value sql.NullInt64, labels metrix.LabelSet) {
	if value.Valid {
		gauge.Observe(float64(value.Int64), labels)
	}
}

func (c *Collector) collectAGCluster(ctx context.Context) error {
	var quorumState int64
	if err := c.queryRow(ctx, queryAGCluster, "AG cluster", &quorumState); err != nil {
		return err
	}

	c.metrics.ag.clusterQuorum.ObserveStateSet(agQuorumStates.point(quorumState))
	return nil
}

func (c *Collector) collectAGClusterMembers(ctx context.Context) error {
	m := &c.metrics.ag
	return c.queryRows(ctx, queryAGClusterMembers, "AG cluster members", func(rows *sql.Rows) error {
		var member string
		var state int64
		var votes sql.NullInt64 // NULL without a Windows cluster
		if err := rows.Scan(&member, &state, &votes); err != nil {
			return err
		}

		labels := c.metrics.clusterMemberLabels(member)
		m.clusterMember.ObserveStateSet(agMemberStates.point(state), labels)
		observeReported(m.clusterMemberVotes, votes, labels)
		return nil
	})
}

func (c *Collector) collectAGFailoverReadiness(ctx context.Context) error {
	m := &c.metrics.ag
	return c.queryRows(ctx, queryAGFailoverReadiness, "AG failover readiness", func(rows *sql.Rows) error {
		var group, replica, database string
		var ready, joined int64
		if err := rows.Scan(&group, &replica, &database, &ready, &joined); err != nil {
			return err
		}

		labels := c.metrics.agDatabaseLabels(group, replica, database)
		m.databaseFailover.ObserveStateSet(agFailoverStates.point(ready), labels)
		m.databaseJoined.ObserveStateSet(agJoinedStates.point(joined), labels)
		return nil
	})
}

func (c *Collector) collectAGPageRepair(ctx context.Context) error {
	m := &c.metrics.ag
	return c.queryRows(ctx, queryAGPageRepair, "AG auto page repair", func(rows *sql.Rows) error {
		var database string
		var successful, failed int64
		if err := rows.Scan(&database, &successful, &failed); err != nil {
			return err
		}
		if strings.TrimSpace(database) == "" {
			return nil
		}

		labels := c.metrics.databaseLabels(database)
		m.pageRepairSuccessful.Observe(float64(successful), labels)
		m.pageRepairFailed.Observe(float64(failed), labels)
		return nil
	})
}

func (c *Collector) collectAGThreads(ctx context.Context) error {
	m := &c.metrics.ag
	return c.queryRows(ctx, queryAGThreads, "AG threads", func(rows *sql.Rows) error {
		var group string
		var capture, redo, parallelRedo int64
		if err := rows.Scan(&group, &capture, &redo, &parallelRedo); err != nil {
			return err
		}

		labels := c.metrics.agLabels(group)
		m.captureThreads.Observe(float64(capture), labels)
		m.redoThreads.Observe(float64(redo), labels)
		m.parallelRedoThreads.Observe(float64(parallelRedo), labels)
		return nil
	})
}
