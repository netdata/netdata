// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	c.reconcileInventory()
	pools, vdevs, err := c.query(ctx)
	if err != nil {
		if pools == nil {
			return err
		}

		// A partial scan still supplies pool readings and any vdevs already read.
		// Only a complete scan can retire vdevs. Keep gaps for the rest.
		c.Limit("zfspool:list-vdevs", 1, time.Hour).Warning(err)
		for path := range c.current.vdevs {
			if _, ok := vdevs[path]; !ok {
				vdevs[path] = ""
			}
		}
	}

	before := c.current
	if err := c.setCharts(pools, vdevs); err != nil {
		return err
	}
	if before.templates != c.current.templates {
		c.previous = before
		c.changedAt = c.retention.SuccessfulCommits()
	}
	for name, pool := range pools {
		c.current.pools[name].write(pool)
	}
	for path, state := range vdevs {
		c.current.vdevs[path].ObservePoint(vdevHealth(state))
	}
	return ctx.Err()
}

// On error, a non-nil pool inventory means only the vdev scan failed.
func (c *Collector) query(ctx context.Context) (map[string]zpoolEntry, map[string]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	pools, err := c.queryPools(ctx)
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if err != nil {
		return nil, nil, err
	}

	vdevs := make(map[string]string)
	for name := range pools {
		entries, err := c.queryVdevs(ctx, name)
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if err != nil {
			return pools, vdevs, err
		}
		for _, v := range entries {
			if v.health != "" && v.health != "-" {
				vdevs[v.vdev] = v.health
			}
		}
	}
	return pools, vdevs, nil
}
