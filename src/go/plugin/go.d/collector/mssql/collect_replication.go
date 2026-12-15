// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const noLatencySentinel = 999999

func (c *Collector) collectReplicationStatus(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	// First collect monitor data (status, latency, etc.)
	rows, err := c.db.QueryContext(ctx, queryReplicationStatus)
	if err != nil {
		// Replication may not be configured, don't treat as error
		c.Debugf("replication status query failed (may not be configured): %v", err)
		return nil
	}
	defer rows.Close()

	for rows.Next() {
		var pubDB, publication string
		var status, warning, worstLatency, bestLatency, avgLatency, runningAgents int64
		if err := rows.Scan(&pubDB, &publication, &status, &warning, &worstLatency, &bestLatency, &avgLatency, &runningAgents); err != nil {
			c.Debugf("replication scan error: %v", err)
			continue
		}

		pubDB = strings.TrimSpace(pubDB)
		publication = strings.TrimSpace(publication)

		labels := c.metrics.publicationLabels(pubDB, publication)

		c.metrics.replicationStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"started":     status == 1,
			"succeeded":   status == 2,
			"in_progress": status == 3,
			"idle":        status == 4,
			"retrying":    status == 5,
			"failed":      status == 6,
		}}, labels)

		c.metrics.replicationWarningStatus.ObserveStateSet(metrix.StateSetPoint{States: map[string]bool{
			"expiration":          warning&0x01 != 0,
			"latency":             warning&0x02 != 0,
			"merge_expiration":    warning&0x04 != 0,
			"merge_slow_duration": warning&0x08 != 0,
			"merge_fast_duration": warning&0x10 != 0,
			"merge_fast_speed":    warning&0x20 != 0,
			"merge_slow_speed":    warning&0x40 != 0,
		}}, labels)

		c.metrics.replicationLatencyAvg.Observe(float64(avgLatency), labels)
		// Handle the noLatencySentinel for "no value" (only bestLatency uses sentinel in query)
		if bestLatency == noLatencySentinel {
			bestLatency = 0
		}
		c.metrics.replicationLatencyBest.Observe(float64(bestLatency), labels)
		c.metrics.replicationLatencyWorst.Observe(float64(worstLatency), labels)
		c.metrics.replicationAgentsRunning.Observe(float64(runningAgents), labels)
	}

	if err := rows.Err(); err != nil {
		return err
	}

	// Now collect subscription counts from MSpublications/MSsubscriptions
	rows2, err := c.db.QueryContext(ctx, querySubscriptionCount)
	if err != nil {
		c.Debugf("subscription count query failed: %v", err)
		return nil
	}
	defer rows2.Close()

	for rows2.Next() {
		var pubDB, publication string
		var subCount int64
		if err := rows2.Scan(&pubDB, &publication, &subCount); err != nil {
			continue
		}

		pubDB = strings.TrimSpace(pubDB)
		publication = strings.TrimSpace(publication)
		labels := c.metrics.publicationLabels(pubDB, publication)
		c.metrics.replicationSubscriptions.Observe(float64(subCount), labels)
	}

	return rows2.Err()
}
