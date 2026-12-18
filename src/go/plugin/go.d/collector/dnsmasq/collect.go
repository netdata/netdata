// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"context"
	"fmt"
)

// statisticNames are the CHAOS TXT names that dnsmasq answers with its statistics. auth.bind is left out: builds
// without authoritative DNS support do not answer it.
var statisticNames = []string{
	"servers.bind",
	"cachesize.bind",
	"insertions.bind",
	"evictions.bind",
	"hits.bind",
	"misses.bind",
}

// queryStatistics asks dnsmasq for every statistic. Any failed query fails the poll, and so does a poll in which
// dnsmasq returned none of them.
func (c *Collector) queryStatistics(ctx context.Context) (statistics, error) {
	var stats statistics
	for _, name := range statisticNames {
		if err := ctx.Err(); err != nil {
			return statistics{}, err
		}
		records, err := c.queryTXT(ctx, name)
		if err != nil {
			return statistics{}, fmt.Errorf("query %s at %s: %w", name, c.Address, err)
		}
		for _, record := range records {
			if err := stats.parse(record); err != nil {
				return statistics{}, fmt.Errorf("parse %s from %s: %w", name, c.Address, err)
			}
		}
	}
	// A canceled cycle publishes nothing, even when the last answer arrived.
	if err := ctx.Err(); err != nil {
		return statistics{}, err
	}
	if stats == (statistics{}) {
		return statistics{}, fmt.Errorf("%s returned no dnsmasq statistics", c.Address)
	}
	return stats, nil
}
