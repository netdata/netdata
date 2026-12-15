// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectSharding(ctx context.Context, s *snapshot) error {
	var err error
	s.nodes, err = c.conn.shardNodes(ctx)
	if err != nil {
		return fmt.Errorf("shard nodes: %w", err)
	}
	s.dbPartitioning, err = c.conn.shardDatabasesPartitioning(ctx)
	if err != nil {
		return fmt.Errorf("shard database partitioning: %w", err)
	}
	s.collectionPartitioning, err = c.conn.shardCollectionsPartitioning(ctx)
	if err != nil {
		return fmt.Errorf("shard collection partitioning: %w", err)
	}
	s.chunks, err = c.conn.shardChunks(ctx)
	if err != nil {
		return fmt.Errorf("shard chunks: %w", err)
	}
	s.chunksComplete = true
	return nil
}

func (m *mongoMetrics) observeSharding(shards []string, s snapshot) {
	if n := s.nodes; n != nil {
		m.nodes.ObserveFields(map[string]float64{"aware": float64(n.ShardAware), "unaware": float64(n.ShardUnaware)})
	} else {
		m.nodes.ObservePoint(m.nodes.gap)
	}
	m.observePartitioning(m.shardDatabases, s.dbPartitioning)
	m.observePartitioning(m.shardCollections, s.collectionPartitioning)

	for i, shard := range shards {
		labels := m.meter.LabelSet(metrix.Label{Key: "shard_id", Value: shard})
		if !s.chunksComplete {
			m.shard.ObservePoint(m.shard.gap, labels)
			continue
		}
		m.shard.ObserveFields(map[string]float64{"chunks": float64(s.chunks[i].Chunks)}, labels)
	}
}

func (m *mongoMetrics) observePartitioning(g metricGroup, v *documentPartitionedResult) {
	if v == nil {
		g.ObservePoint(g.gap)
		return
	}
	g.ObserveFields(
		map[string]float64{"partitioned": float64(v.Partitioned), "unpartitioned": float64(v.UnPartitioned)},
	)
}
