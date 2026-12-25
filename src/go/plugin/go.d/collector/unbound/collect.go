// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"cmp"
	"context"
	"fmt"
)

// check does not reset the counters of the server: it also runs when a user tests a configuration.
func (c *Collector) check(ctx context.Context) error {
	stats, err := c.readStats(ctx, commandStatsNoReset)
	if err != nil {
		return err
	}

	// Lets the first poll of cumulative counters see whether the averages are new.
	c.prevCacheMisses = stats.total["num.cachemiss"]

	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	command := commandStats
	if c.Cumulative {
		command = commandStatsNoReset
	}

	stats, err := c.readStats(ctx, command)
	if err != nil {
		return err
	}

	if c.Cumulative {
		// The averages are since the start of Unbound. Without new cache misses, no query needed recursion.
		cacheMisses := stats.total["num.cachemiss"]
		if cacheMisses == c.prevCacheMisses {
			stats.zeroAverages()
		}
		c.prevCacheMisses = cacheMisses
	}

	if err := c.addThreadCharts(stats.threads); err != nil {
		return fmt.Errorf("add thread charts: %w", err)
	}
	c.metrics.write(stats)

	return nil
}

func (c *Collector) readStats(ctx context.Context, command string) (*serverStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stats, err := c.client.readStats(command)
	// When the job stops during the read, return the cancellation.
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return nil, fmt.Errorf("read the Unbound statistics: %w", err)
	}

	return stats, nil
}
