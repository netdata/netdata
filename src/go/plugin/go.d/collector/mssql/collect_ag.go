// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) checkHadrEnabled(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var enabled sql.NullInt64
	err := c.db.QueryRowContext(ctx, queryHadrEnabled).Scan(&enabled)
	if err != nil {
		return fmt.Errorf("HADR enabled check failed: %w", err)
	}

	c.hadrEnabled = enabled.Valid && enabled.Int64 == 1

	if c.hadrEnabled {
		c.Debugf("Always On Availability Groups is enabled")
	} else {
		c.Debugf("Always On Availability Groups is not enabled, skipping AG metrics")
	}

	return nil
}

// agDatabaseReplicaQuery returns the appropriate query for the SQL Server version
func agDatabaseReplicaQuery(majorVersion int) string {
	if majorVersion >= 13 { // SQL Server 2016+
		return queryAGDatabaseReplicas16
	}
	return queryAGDatabaseReplicasPre16 // SQL Server 2012-2014
}

func (c *Collector) collectAvailabilityGroups(ctx context.Context) error {
	if err := c.collectAGHealth(ctx); err != nil {
		return err
	}
	if err := c.collectAGReplicaStates(ctx); err != nil {
		return err
	}
	if err := c.collectAGDatabaseReplicas(ctx); err != nil {
		return err
	}
	if err := c.collectAGCluster(ctx); err != nil {
		c.Debugf("AG cluster query failed (WSFC may not be configured): %v", err)
	}
	if err := c.collectAGClusterMembers(ctx); err != nil {
		c.Debugf("AG cluster members query failed: %v", err)
	}
	if err := c.collectAGFailoverReadiness(ctx); err != nil {
		c.Debugf("AG failover readiness query failed: %v", err)
	}
	if err := c.collectAGAutoPageRepair(ctx); err != nil {
		c.Debugf("AG auto page repair query failed: %v", err)
	}
	if c.currentMajorVersion() >= 15 { // SQL Server 2019+
		if err := c.collectAGThreads(ctx); err != nil {
			c.Debugf("AG threads query failed: %v", err)
		}
	}
	return nil
}

func (c *Collector) collectAGHealth(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryAGHealth)
	if err != nil {
		return fmt.Errorf("AG health query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var agName string
		var syncHealth, primaryRecoveryHealth, secondaryRecoveryHealth int64
		if err := rows.Scan(&agName, &syncHealth, &primaryRecoveryHealth, &secondaryRecoveryHealth); err != nil {
			c.Debugf("AG health scan failed: %v", err)
			continue
		}

		agName = strings.TrimSpace(agName)

		labels := c.metrics.meter.LabelSet(metrix.Label{Key: "ag_name", Value: agName})

		c.metrics.agSyncHealthStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"not_healthy":       syncHealth == 0,
			"partially_healthy": syncHealth == 1,
			"healthy":           syncHealth == 2,
		}}, labels)

		c.metrics.agRecoveryStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"primary_online":        primaryRecoveryHealth == 1,
			"primary_in_progress":   primaryRecoveryHealth == 0,
			"secondary_online":      secondaryRecoveryHealth == 1,
			"secondary_in_progress": secondaryRecoveryHealth == 0,
		}}, labels)
	}

	return rows.Err()
}

func (c *Collector) collectAGReplicaStates(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryAGReplicaStates)
	if err != nil {
		return fmt.Errorf("AG replica states query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var agName, replicaServer, availMode, failoverMode string
		var role, connState, syncHealth int64
		if err := rows.Scan(&agName, &replicaServer, &availMode, &failoverMode,
			&role, &connState, &syncHealth); err != nil {
			c.Debugf("AG replica state scan failed: %v", err)
			continue
		}

		agName = strings.TrimSpace(agName)
		replicaServer = strings.TrimSpace(replicaServer)

		labels := c.metrics.meter.LabelSet(
			metrix.Label{Key: "ag_name", Value: agName},
			metrix.Label{Key: "replica_server", Value: replicaServer},
			metrix.Label{
				Key:   "availability_mode",
				Value: availMode,
			},
			metrix.Label{Key: "failover_mode", Value: failoverMode},
		)

		c.metrics.agReplicaRoleState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"primary":   role == 1,
			"secondary": role == 2,
			"resolving": role == 0,
			"unknown":   role == -1,
		}}, labels)

		c.metrics.agReplicaConnectedState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"connected":    connState == 1,
			"disconnected": connState == 0,
			"unknown":      connState == -1,
		}}, labels)

		c.metrics.agReplicaSyncHealthStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"not_healthy":       syncHealth == 0,
			"partially_healthy": syncHealth == 1,
			"healthy":           syncHealth == 2,
		}}, labels)
	}

	return rows.Err()
}

func (c *Collector) collectAGDatabaseReplicas(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	query := agDatabaseReplicaQuery(c.currentMajorVersion())
	rows, err := c.db.QueryContext(ctx, query)
	if err != nil {
		return fmt.Errorf("AG database replicas query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var agName, replicaServer, dbName string
		var syncState, isSuspended int64
		var logSendQueue, logSendRate, redoQueue, redoRate, filestreamRate int64
		var secondaryLag int64

		if err := rows.Scan(
			&agName, &replicaServer, &dbName,
			&syncState, &isSuspended,
			&logSendQueue, &logSendRate,
			&redoQueue, &redoRate, &filestreamRate,
			&secondaryLag,
		); err != nil {
			c.Debugf("AG database replica scan failed: %v", err)
			continue
		}

		agName = strings.TrimSpace(agName)
		replicaServer = strings.TrimSpace(replicaServer)
		dbName = strings.TrimSpace(dbName)

		if dbName == "" {
			continue
		}

		labels := c.metrics.replicaDatabaseLabels(agName, replicaServer, dbName)

		c.metrics.agDBSyncState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"not_synchronizing": syncState == 0,
			"synchronizing":     syncState == 1,
			"synchronized":      syncState == 2,
			"reverting":         syncState == 3,
			"initializing":      syncState == 4,
		}}, labels)

		// queue sizes and rates (already converted to bytes in SQL)
		c.metrics.agDBLogSendQueueSize.Observe(float64(logSendQueue), labels)
		c.metrics.agDBLogSendRate.Observe(float64(logSendRate), labels)
		c.metrics.agDBRedoQueueSize.Observe(float64(redoQueue), labels)
		c.metrics.agDBRedoRate.Observe(float64(redoRate), labels)
		c.metrics.agDBFilestreamSendRate.Observe(float64(filestreamRate), labels)

		c.metrics.agDBSuspensionStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"active":    isSuspended == 0,
			"suspended": isSuspended != 0,
		}}, labels)

		// secondary lag (only meaningful on SQL 2016+, -1 = not available)
		if secondaryLag >= 0 {
			c.metrics.agDBSecondaryLagSeconds.Observe(float64(secondaryLag), labels)
		}
	}

	return rows.Err()
}

func (c *Collector) collectAGCluster(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var quorumState int64
	err := c.db.QueryRowContext(ctx, queryAGCluster).Scan(&quorumState)
	if err != nil {
		return fmt.Errorf("AG cluster query failed: %w", err)
	}

	c.metrics.agClusterQuorumState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
		"normal":  quorumState == 1,
		"forced":  quorumState == 2,
		"unknown": quorumState == 0,
	}})

	return nil
}

func (c *Collector) collectAGClusterMembers(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryAGClusterMembers)
	if err != nil {
		return fmt.Errorf("AG cluster members query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var memberName string
		var memberState, quorumVotes int64
		if err := rows.Scan(&memberName, &memberState, &quorumVotes); err != nil {
			c.Debugf("AG cluster member scan failed: %v", err)
			continue
		}

		memberName = strings.TrimSpace(memberName)

		labels := c.metrics.meter.LabelSet(metrix.Label{Key: "cluster_member", Value: memberName})

		c.metrics.agClusterMemberState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"up":   memberState == 1,
			"down": memberState == 0,
		}}, labels)
		c.metrics.agClusterMemberQuorumVotes.Observe(float64(quorumVotes), labels)
	}

	return rows.Err()
}

func (c *Collector) collectAGFailoverReadiness(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryAGFailoverReadiness)
	if err != nil {
		return fmt.Errorf("AG failover readiness query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var agName, replicaServer, dbName string
		var isFailoverReady, isDatabaseJoined int64
		if err := rows.Scan(&agName, &replicaServer, &dbName, &isFailoverReady, &isDatabaseJoined); err != nil {
			c.Debugf("AG failover readiness scan failed: %v", err)
			continue
		}

		agName = strings.TrimSpace(agName)
		replicaServer = strings.TrimSpace(replicaServer)
		dbName = strings.TrimSpace(dbName)

		labels := c.metrics.replicaDatabaseLabels(agName, replicaServer, dbName)

		c.metrics.agDBFailoverStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"ready":     isFailoverReady != 0,
			"not_ready": isFailoverReady == 0,
		}}, labels)

		c.metrics.agDBJoinedState.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"joined":     isDatabaseJoined != 0,
			"not_joined": isDatabaseJoined == 0,
		}}, labels)
	}

	return rows.Err()
}

func (c *Collector) collectAGAutoPageRepair(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryAGAutoPageRepair)
	if err != nil {
		return fmt.Errorf("AG auto page repair query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var dbName string
		var successfulRepairs, failedRepairs int64
		if err := rows.Scan(&dbName, &successfulRepairs, &failedRepairs); err != nil {
			c.Debugf("AG page repair scan failed: %v", err)
			continue
		}

		dbName = strings.TrimSpace(dbName)

		if dbName == "" {
			continue
		}

		labels := c.metrics.databaseLabels(dbName)

		c.metrics.agPageRepairSuccessful.Observe(float64(successfulRepairs), labels)
		c.metrics.agPageRepairFailed.Observe(float64(failedRepairs), labels)
	}

	return rows.Err()
}

func (c *Collector) collectAGThreads(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryAGThreads)
	if err != nil {
		return fmt.Errorf("AG threads query failed: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var agName string
		var captureThreads, redoThreads, parallelRedoThreads int64
		if err := rows.Scan(&agName, &captureThreads, &redoThreads, &parallelRedoThreads); err != nil {
			c.Debugf("AG threads scan failed: %v", err)
			continue
		}

		labels := c.metrics.meter.LabelSet(metrix.Label{Key: "ag_name", Value: strings.TrimSpace(agName)})

		c.metrics.agCaptureThreads.Observe(float64(captureThreads), labels)
		c.metrics.agRedoThreads.Observe(float64(redoThreads), labels)
		c.metrics.agParallelRedoThreads.Observe(float64(parallelRedoThreads), labels)
	}

	return rows.Err()
}
