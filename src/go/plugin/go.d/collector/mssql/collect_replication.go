// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
)

// noLatency is what queryReplicationStatus returns for a publication without a best latency.
const noLatency = 999999

// collectReplication reads the distribution database, which exists only on a distributor.
func (c *Collector) collectReplication(ctx context.Context) error {
	if err := c.collectPublicationsAndSubscriptions(ctx); err != nil {
		c.Debugf("replication metrics are unavailable (replication may not be configured): %v", err)
	}
	return nil
}

func (c *Collector) collectPublicationsAndSubscriptions(ctx context.Context) error {
	var publications, subscriptions bool
	err := c.queryRow(ctx, queryReplicationAccess, "replication permissions", &publications, &subscriptions)
	if err != nil || !publications {
		return err
	}
	if err := c.collectPublications(ctx); err != nil || !subscriptions {
		return err
	}
	return c.collectSubscriptions(ctx)
}

func (c *Collector) collectPublications(ctx context.Context) error {
	m := &c.metrics.replication
	return c.writeRows(ctx, queryReplicationStatus, "replication status", func(rows *sql.Rows) (func(), error) {
		var database, publication string
		var status, warnings, worst, best, average, agents int64
		err := rows.Scan(&database, &publication, &status, &warnings, &worst, &best, &average, &agents)
		if err != nil {
			return nil, err
		}
		if best == noLatency {
			best = 0
		}

		return func() {
			labels := c.metrics.publicationLabels(database, publication)
			m.status.ObserveStateSet(replicationStates.point(status), labels)
			m.warnings.ObserveStateSet(replicationWarningPoint(warnings), labels)
			m.latencyAvg.Observe(float64(average), labels)
			m.latencyBest.Observe(float64(best), labels)
			m.latencyWorst.Observe(float64(worst), labels)
			m.agentsRunning.Observe(float64(agents), labels)
		}, nil
	})
}

func (c *Collector) collectSubscriptions(ctx context.Context) error {
	return c.writeRows(ctx, querySubscriptionCount, "subscription count", func(rows *sql.Rows) (func(), error) {
		var database, publication string
		var count int64
		if err := rows.Scan(&database, &publication, &count); err != nil {
			return nil, err
		}
		return func() {
			c.metrics.replication.subscriptions.Observe(
				float64(count), c.metrics.publicationLabels(database, publication))
		}, nil
	})
}
