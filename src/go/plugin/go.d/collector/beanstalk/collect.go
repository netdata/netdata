// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"
)

// tubeDiscoveryInterval is how often list-tubes refreshes the selected tubes.
const tubeDiscoveryInterval = time.Minute

// check succeeds when every query of a collection succeeds. It writes no metrics, but tracks the tubes it reads, so
// the first collection gives a tube it cannot read gaps instead of no charts.
func (c *Collector) check(ctx context.Context) error {
	if _, err := c.readServerStats(ctx); err != nil {
		return err
	}

	tubes, err := c.readTubeStats(ctx)
	if err != nil {
		return err
	}
	for _, stats := range tubes {
		c.trackTube(stats.Name)
	}

	return nil
}

// collect fails when it cannot read the server statistics or the context ends. A failed tube query ends the
// collection: the tubes read before it are written, and the others get gaps.
func (c *Collector) collect(ctx context.Context) error {
	server, err := c.readServerStats(ctx)
	if err != nil {
		// When the job stops during the collection, report the cancellation, not the failure it caused.
		return cmp.Or(ctx.Err(), err)
	}

	tubes, tubesErr := c.readTubeStats(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if tubesErr != nil {
		c.Limit("beanstalk:tubes", 1, time.Hour).Warningf("incomplete tube statistics: %v", tubesErr)
	}

	c.writeMetrics(server, tubes, tubesErr == nil)

	return nil
}

// readServerStats connects when needed and reads the server statistics.
func (c *Collector) readServerStats(ctx context.Context) (*serverStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.connect(); err != nil {
		return nil, err
	}

	stats, err := c.conn.queryStats()
	if err != nil {
		c.disconnect()
		return nil, err
	}

	return stats, nil
}

// readTubeStats reads the statistics of the selected tubes. It stops at the first failed query and returns the
// statistics read before it with the error.
func (c *Collector) readTubeStats(ctx context.Context) ([]*tubeStats, error) {
	if err := c.discoverTubes(ctx); err != nil {
		return nil, err
	}

	tubes := make([]*tubeStats, 0, len(c.selectedTubes))
	for i, name := range c.selectedTubes {
		if name == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		stats, err := c.conn.queryStatsTube(name)
		if err != nil {
			c.disconnect()
			return tubes, err
		}
		if stats == nil || stats.Name == "" {
			// The tube is gone. Don't query it again until the next list-tubes.
			c.selectedTubes[i] = ""
			continue
		}
		tubes = append(tubes, stats)
	}

	return tubes, ctx.Err()
}

// discoverTubes runs list-tubes when the last successful run is older than tubeDiscoveryInterval, and keeps the
// names that tube_selector matches.
func (c *Collector) discoverTubes(ctx context.Context) error {
	now := c.now()
	if now.Sub(c.lastDiscovery) <= tubeDiscoveryInterval {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	names, err := c.conn.queryListTubes()
	if err != nil {
		c.disconnect()
		return err
	}

	c.selectedTubes = slices.DeleteFunc(names, func(name string) bool { return !c.tubeMatcher.MatchString(name) })
	c.lastDiscovery = now
	c.Debugf("discovered %d matching tubes", len(c.selectedTubes))

	return nil
}

// connect opens the connection when there is none. Each query that fails calls disconnect: a reply that arrives
// after the timeout would otherwise be read as the reply to the next command.
func (c *Collector) connect() error {
	if c.conn != nil {
		return nil
	}

	conn := c.newConn(c.Config, c.Logger)
	if err := conn.connect(); err != nil {
		return fmt.Errorf("connect to beanstalkd: %w", err)
	}
	c.conn = conn

	return nil
}

func (c *Collector) disconnect() {
	if c.conn == nil {
		return
	}

	if err := c.conn.disconnect(); err != nil {
		c.Warningf("disconnect from beanstalkd: %v", err)
	}
	c.conn = nil
}
