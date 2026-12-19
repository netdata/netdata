// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// poll stops at the first failed command. A tube error leaves the preceding responses usable.
func (c *Collector) poll(ctx context.Context) (*beanstalkdStats, []*tubeStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config, c.Logger)
		if err := conn.connect(); err != nil {
			return nil, nil, fmt.Errorf("connect: %w", err)
		}
		c.conn = conn
	}

	stats, err := c.conn.queryStats()
	if err != nil {
		c.Cleanup(ctx)
		return nil, nil, fmt.Errorf("stats: %w", err)
	}

	tubes, err := c.queryTubes(ctx)
	return stats, tubes, err
}

func (c *Collector) queryTubes(ctx context.Context) ([]*tubeStats, error) {
	now := c.now()
	if now.Sub(c.lastDiscovery) > time.Minute {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names, err := c.conn.queryListTubes()
		if err != nil {
			return nil, fmt.Errorf("list-tubes: %w", err)
		}
		c.discoveredTubes = slices.DeleteFunc(names, func(s string) bool { return !c.tubeMatcher.MatchString(s) })
		c.lastDiscovery = now
		c.Debugf("discovered %d matching tubes", len(c.discoveredTubes))
	}

	tubes := make([]*tubeStats, 0, len(c.discoveredTubes))
	for i, name := range c.discoveredTubes {
		if name == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		stats, err := c.conn.queryStatsTube(name)
		if err != nil {
			return tubes, fmt.Errorf("stats-tube %q: %w", name, err)
		}
		if stats == nil || stats.Name == "" {
			// Don't query a vanished tube again until the next list-tubes.
			c.discoveredTubes[i] = ""
			continue
		}
		tubes = append(tubes, stats)
	}
	return tubes, ctx.Err()
}
