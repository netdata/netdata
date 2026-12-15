// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"context"
	"fmt"
)

type snapshot struct {
	status                                 *documentServerStatus
	databases                              map[string]*documentDBStats
	databasesComplete                      bool
	replicaSet                             *documentReplSetStatus
	nodes                                  *documentShardNodesResult
	dbPartitioning, collectionPartitioning *documentPartitionedResult
	chunks                                 []documentShardChunks
	chunksComplete                         bool
}

// Stop at the first error. Check requires all configured commands, while Collect
// can publish everything read before a secondary command failed.
func (c *Collector) collect(ctx context.Context) (snapshot, error) {
	var s snapshot
	if err := ctx.Err(); err != nil {
		return s, err
	}
	if err := c.conn.initClient(ctx, c.URI, c.Timeout.Duration()); err != nil {
		return s, fmt.Errorf("init mongo conn: %w", err)
	}
	status, err := c.conn.serverStatus(ctx)
	if err != nil {
		return s, fmt.Errorf("serverStatus command failed: %w", err)
	}
	s.status = status
	if c.dbSelector != nil {
		if err := c.collectDBStats(ctx, &s); err != nil {
			return s, err
		}
	}
	if status.Repl != nil {
		rs, err := c.conn.replSetGetStatus(ctx)
		if err != nil {
			return s, fmt.Errorf("replSetGetStatus command failed: %w", err)
		}
		s.replicaSet = rs
	}
	if status.Process == mongos {
		if err := c.collectSharding(ctx, &s); err != nil {
			return s, err
		}
	}
	return s, ctx.Err()
}

// Keep only identities from complete inventories, never a previous measurement.
// A failed or skipped command leaves gaps. A successful empty list retires its charts.
type inventory struct {
	databases        []string
	memberPeerCharts map[string]bool
	sharded          bool
	shards           []string
}

func (inv *inventory) update(s snapshot) {
	if s.databasesComplete {
		inv.databases = make([]string, 0, len(s.databases))
		for db := range s.databases {
			inv.databases = append(inv.databases, db)
		}
	}
	if s.replicaSet != nil {
		// A member's first appearance determines its peer charts until it
		// leaves the set. Following a new primary only changes the readings.
		peers := make(map[string]bool, len(s.replicaSet.Members))
		for _, member := range s.replicaSet.Members {
			enabled, known := inv.memberPeerCharts[member.Name]
			if !known {
				enabled = member.Self == nil
			}
			peers[member.Name] = enabled
		}
		inv.memberPeerCharts = peers
	}
	if s.status.Process == mongos {
		inv.sharded = true
	}
	if s.chunksComplete {
		inv.shards = make([]string, len(s.chunks))
		for i, row := range s.chunks {
			inv.shards[i] = row.Shard
		}
	}
}
