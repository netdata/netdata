// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"fmt"
)

type (
	// shardingSnapshot is the part of a snapshot read from the cluster's config database, on mongos only.
	shardingSnapshot struct {
		nodes          *shardNodes
		databases      *partitioning
		collections    *partitioning
		chunks         map[string]int64 // by shard
		chunksComplete bool
	}
	shardNodes struct {
		aware   int64
		unaware int64
	}
	partitioning struct {
		partitioned   int64
		unpartitioned int64
	}
)

func (c *Collector) collectSharding(ctx context.Context, s *shardingSnapshot) error {
	var err error

	if s.nodes, err = c.conn.shardNodes(ctx); err != nil {
		return fmt.Errorf("shard nodes: %w", err)
	}
	if s.databases, err = c.conn.shardDatabases(ctx); err != nil {
		return fmt.Errorf("shard database partitioning: %w", err)
	}
	if s.collections, err = c.conn.shardCollections(ctx); err != nil {
		return fmt.Errorf("shard collection partitioning: %w", err)
	}
	if s.chunks, err = c.conn.shardChunks(ctx); err != nil {
		return fmt.Errorf("shard chunks: %w", err)
	}
	s.chunksComplete = true

	return nil
}
