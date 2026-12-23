// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

const discoveryEvery = 5

type instances struct {
	pools   map[string]client.StoragePool
	sdcs    map[string]client.Sdc
	charted bool
}

func (c *Collector) fetchStatistics(ctx context.Context) (client.SelectedStatistics, error) {
	c.runs++
	if c.discovered == nil || c.runs%discoveryEvery == 0 {
		if err := c.discover(ctx); err != nil {
			// Retry discovery on the next call, before requesting any more statistics.
			c.discovered = nil
			return client.SelectedStatistics{}, fmt.Errorf("discover instances: %w", err)
		}
	}

	stats, err := c.client.SelectedStatistics(ctx, query)
	if err != nil {
		return client.SelectedStatistics{}, fmt.Errorf("query selected statistics: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return client.SelectedStatistics{}, err
	}
	// Keep a successful discovery for retries, but materialize it only after
	// statistics succeed. The next discovery can supersede an uncharted inventory.
	if !c.discovered.charted {
		if err := c.addInstanceCharts(); err != nil {
			return client.SelectedStatistics{}, err
		}
		c.discovered.charted = true
	}
	return stats, nil
}

func (c *Collector) discover(ctx context.Context) error {
	ins, err := c.client.Instances(ctx)
	if err != nil {
		return err
	}
	c.Debugf("discovered %d storage pools and %d SDCs", len(ins.StoragePoolList), len(ins.SdcList))

	c.discovered = &instances{
		pools: make(map[string]client.StoragePool, len(ins.StoragePoolList)),
		sdcs:  make(map[string]client.Sdc, len(ins.SdcList)),
	}
	for _, pool := range ins.StoragePoolList {
		c.discovered.pools[pool.ID] = pool
	}
	for _, sdc := range ins.SdcList {
		c.discovered.sdcs[sdc.ID] = sdc
	}
	return nil
}
