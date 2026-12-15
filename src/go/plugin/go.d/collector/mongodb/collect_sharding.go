// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"fmt"
)

type (
	// shardingSnapshot is the part of a snapshot read from the cluster's config database, on mongos only.
	shardingSnapshot struct {
		nodes              *shardNodes
		databases          *shardedDatabases
		shardedCollections *int64
		chunks             map[string]int64 // by shard
		chunksComplete     bool
	}
	shardNodes struct {
		aware   int64
		unaware int64
	}
	// shardedDatabases splits the databases of the cluster by whether they have a sharded collection. MongoDB 6.0 and
	// later have no other way to tell that a database is sharded.
	shardedDatabases struct {
		partitioned   int64
		unpartitioned int64
	}
)

func (c *Collector) collectSharding(ctx context.Context, s *shardingSnapshot) error {
	var err error

	if s.nodes, err = c.conn.shardNodes(ctx); err != nil {
		return fmt.Errorf("shard nodes: %w", err)
	}

	collections, err := c.conn.shardedCollections(ctx)
	if err != nil {
		return fmt.Errorf("sharded collections: %w", err)
	}
	var total int64
	for _, count := range collections {
		total += count
	}
	s.shardedCollections = &total

	databases, err := c.conn.clusterDatabases(ctx)
	if err != nil {
		return fmt.Errorf("databases of the cluster: %w", err)
	}
	s.databases = splitDatabases(databases, collections)

	if s.chunks, err = c.conn.shardChunks(ctx); err != nil {
		return fmt.Errorf("shard chunks: %w", err)
	}
	s.chunksComplete = true

	return nil
}

func splitDatabases(names []string, shardedCollections map[string]int64) *shardedDatabases {
	var databases shardedDatabases
	for _, name := range names {
		if shardedCollections[name] > 0 {
			databases.partitioned++
		} else {
			databases.unpartitioned++
		}
	}
	return &databases
}
