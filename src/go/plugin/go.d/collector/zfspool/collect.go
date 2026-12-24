// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

// check requires at least one pool, and a readable vdev list for each pool.
func (c *Collector) check(ctx context.Context) error {
	pools, err := c.queryPools(ctx)
	if err != nil {
		return err
	}
	if len(pools) == 0 {
		return errors.New("no pools available")
	}
	for name := range pools {
		if _, err := c.queryVdevs(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

// collect writes the readings of every imported pool and its vdevs. A poll without pools is not an error: it removes
// the charts of the last pool.
func (c *Collector) collect(ctx context.Context) error {
	pools, err := c.queryPools(ctx)
	if err != nil {
		return err
	}

	for name, pool := range pools {
		vdevs, err := c.queryVdevs(ctx, name)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			c.Limit("zfspool:list-vdevs", 1, time.Hour).Warning(err)
			vdevs = c.unreadVdevs(name)
		}
		pool.vdevs = vdevs
	}

	if !c.hasPools(pools) {
		if err := c.setPools(pools); err != nil {
			return err
		}
	}
	for name, pool := range pools {
		c.metrics[name].write(pool)
	}
	return nil
}

func (c *Collector) queryPools(ctx context.Context) (map[string]*poolStatus, error) {
	output, err := c.zpool.listPools(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pools: %w", err)
	}
	pools, err := parsePools(output)
	if err != nil {
		return nil, fmt.Errorf("parse pool list: %w", err)
	}
	return pools, nil
}

func (c *Collector) queryVdevs(ctx context.Context, pool string) (map[string]string, error) {
	output, err := c.zpool.listVdevs(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("list vdevs of pool %q: %w", pool, err)
	}
	vdevs, err := parseVdevs(output)
	if err != nil {
		return nil, fmt.Errorf("parse vdev list of pool %q: %w", pool, err)
	}
	return vdevs, nil
}

// unreadVdevs returns the charted vdevs of a pool without their health. When the vdevs of a pool cannot be listed,
// they are not gone: their charts stay and get no values.
func (c *Collector) unreadVdevs(pool string) map[string]string {
	vdevs := make(map[string]string)
	if m, ok := c.metrics[pool]; ok {
		for path := range m.vdevHealth {
			vdevs[path] = ""
		}
	}
	return vdevs
}

// hasPools reports whether the charted pools and vdevs are exactly the ones of this poll.
func (c *Collector) hasPools(pools map[string]*poolStatus) bool {
	return maps.EqualFunc(pools, c.metrics, func(pool *poolStatus, m *poolMetrics) bool {
		samePath := func(string, metrix.StateSetInstrument) bool { return true }
		return maps.EqualFunc(pool.vdevs, m.vdevHealth, samePath)
	})
}

// setPools replaces the instruments and the template set with one entry for each pool and each vdev.
func (c *Collector) setPools(pools map[string]*poolStatus) error {
	metrics := make(map[string]*poolMetrics, len(pools))
	var entries []chartengine.TemplateEntry

	for name, pool := range pools {
		// The planner routes series by metric name. Hex-encoding the names keeps metric names valid and distinct for
		// every pool and vdev (tank.one and tank_one).
		poolPrefix := fmt.Sprintf("pool_%x", name)
		m := newPoolMetrics(c.store, poolPrefix, name)
		entries = append(entries, poolTemplate(c.charts, poolPrefix, name))

		for path := range pool.vdevs {
			vdevPrefix := fmt.Sprintf("vdev_%x", path)
			m.vdevHealth[path] = newVdevHealth(c.store, vdevPrefix, name, path)
			entries = append(entries, vdevTemplate(c.charts, vdevPrefix, path))
		}
		metrics[name] = m
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile zfspool charts: %w", err)
	}
	c.metrics, c.templates = metrics, templates
	return nil
}
