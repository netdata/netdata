// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

// discoveryEvery is the number of polls between two discoveries of storage pools and SDCs.
const discoveryEvery = 5

func (c *Collector) collect(ctx context.Context) error {
	stats, err := c.poll(ctx)
	if err != nil {
		return err
	}
	// An instance keeps its charts until the job stops, so it gets them only after a complete poll. One that is gone
	// before that leaves no empty charts behind.
	if err := c.addInstanceCharts(); err != nil {
		return err
	}
	c.writeMetrics(stats)
	return nil
}

// poll refreshes the inventory when that is due, and reads the statistics.
func (c *Collector) poll(ctx context.Context) (*client.SelectedStatistics, error) {
	c.polls++
	if c.inventory == nil || c.polls%discoveryEvery == 0 {
		if err := c.discover(ctx); err != nil {
			return nil, fmt.Errorf("discover instances: %w", err)
		}
	}

	stats, err := c.client.SelectedStatistics(ctx)
	if err != nil {
		return nil, fmt.Errorf("query statistics: %w", err)
	}
	return stats, nil
}

// inventory holds the properties of the discovered instances by ID.
type inventory struct {
	pools map[string]client.StoragePool
	sdcs  map[string]client.SDC
}

func (c *Collector) discover(ctx context.Context) error {
	// Without an inventory, the next poll starts with another discovery.
	c.inventory = nil

	instances, err := c.client.Instances(ctx)
	if err != nil {
		return err
	}
	c.Debugf("discovered %d storage pools and %d SDCs", len(instances.StoragePools), len(instances.SDCs))

	inv := &inventory{
		pools: make(map[string]client.StoragePool, len(instances.StoragePools)),
		sdcs:  make(map[string]client.SDC, len(instances.SDCs)),
	}
	for _, pool := range instances.StoragePools {
		inv.pools[pool.ID] = pool
	}
	for _, sdc := range instances.SDCs {
		inv.sdcs[sdc.ID] = sdc
	}
	c.inventory = inv
	return nil
}
