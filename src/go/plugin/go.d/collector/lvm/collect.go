// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

// queryPools runs lvs and returns the thin pools it reports. A running lvs cannot be canceled, so the context is
// checked before and after it.
func (c *Collector) queryPools(ctx context.Context) (map[poolID]poolUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	output, err := c.lvs.report()
	if err != nil {
		return nil, fmt.Errorf("lvs report: %w", err)
	}
	pools, err := parseLVSReport(output)
	if err != nil {
		return nil, fmt.Errorf("parse lvs report: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return pools, nil
}

// collectPools writes the usage of every pool. A report without pools is not an error: it removes the charts of the
// last pool.
func (c *Collector) collectPools(pools map[poolID]poolUsage) error {
	if err := c.keepUnreadablePools(pools); err != nil {
		return err
	}
	if !c.hasPools(pools) {
		if err := c.setPools(pools); err != nil {
			return err
		}
	}
	for id, usage := range pools {
		writePoolUsage(c.poolGauges[id], usage)
	}
	return nil
}

// keepUnreadablePools adds to pools, without readings, the charted pools that lvs left out but that are still active.
// When lvs cannot read the disks of a volume group, it leaves the group out and reports no error, as if the group did
// not exist.
func (c *Collector) keepUnreadablePools(pools map[poolID]poolUsage) error {
	var missing []poolID
	for id := range c.poolGauges {
		if _, ok := pools[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	devices, err := deviceMapperNames(c.sysBlockDir)
	if err != nil {
		return fmt.Errorf("list device-mapper devices: %w", err)
	}
	var unreadable []string
	for _, id := range missing {
		if devices[id.dataDevice()] {
			pools[id] = poolUsage{}
			unreadable = append(unreadable, id.vg+"/"+id.lv)
		}
	}
	if len(unreadable) > 0 {
		slices.Sort(unreadable)
		c.Limit("lvm:unreadable-pools", 1, time.Hour).Warningf(
			"lvs does not report active thin pools, check that their physical volumes are readable: %s",
			strings.Join(unreadable, ", "),
		)
	}
	return nil
}

// hasPools reports whether the charted pools are exactly the given pools.
func (c *Collector) hasPools(pools map[poolID]poolUsage) bool {
	if len(pools) != len(c.poolGauges) {
		return false
	}
	for id := range pools {
		if _, ok := c.poolGauges[id]; !ok {
			return false
		}
	}
	return true
}

// setPools replaces the template set with one entry for each pool, and keeps the gauges of the pools that remain.
func (c *Collector) setPools(pools map[poolID]poolUsage) error {
	entries := make([]chartengine.TemplateEntry, 0, len(pools))
	gauges := make(map[poolID]metrix.SnapshotMeasureSetGauge, len(pools))
	for id := range pools {
		entries = append(entries, poolTemplate(c.poolCharts, id))
		gauge, ok := c.poolGauges[id]
		if !ok {
			gauge = newPoolGauge(c.store, id)
		}
		gauges[id] = gauge
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile thin pool charts: %w", err)
	}
	c.poolGauges, c.templates = gauges, templates
	return nil
}
