// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

// pollPools returns the usage of every thin pool and adds charts for the pools it sees for the first time. A poll
// without any reading fails, but its pools still count as seen.
func (c *Collector) pollPools(ctx context.Context) (map[poolID]poolUsage, error) {
	pools, err := c.queryPools(ctx)
	if err != nil {
		return nil, err
	}
	if len(pools) == 0 {
		return nil, errors.New("no thin pools found")
	}
	if err := c.addPools(pools); err != nil {
		return nil, err
	}
	for _, usage := range pools {
		if usage.hasReadings() {
			return pools, nil
		}
	}
	return nil, errors.New("thin pools have no usage readings")
}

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

// addPools gives the pools without charts their own template entry and gauge. A pool keeps both for the life of the
// job.
func (c *Collector) addPools(pools map[poolID]poolUsage) error {
	var added []poolID
	for id := range pools {
		if _, ok := c.poolGauges[id]; !ok {
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}

	entries := c.templates.Entries()
	for _, id := range added {
		entries = append(entries, poolTemplate(c.poolCharts, id))
	}
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile thin pool charts: %w", err)
	}
	c.templates = templates
	for _, id := range added {
		c.poolGauges[id] = newPoolGauge(c.store, id)
	}
	return nil
}
