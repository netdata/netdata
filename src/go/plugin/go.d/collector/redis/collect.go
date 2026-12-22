// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"fmt"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	reply, err := c.queryInfo(ctx)
	if err != nil {
		return err
	}
	now := time.Now()

	replies := []string{reply}
	if c.server == serverGarnet {
		keyspace, commandstats := c.queryGarnetSections(ctx)
		replies = append(replies, keyspace, commandstats)
	}
	latencies := c.measurePings(ctx)

	// A canceled collection is incomplete, so it must not publish gaps.
	if err := ctx.Err(); err != nil {
		return err
	}

	info := parseInfo(c.server, replies...)
	c.noteFeatures(info)
	c.writeMetrics(info, latencies, now)

	return nil
}

// queryInfo returns the INFO ALL reply. The first reply identifies the server.
func (c *Collector) queryInfo(ctx context.Context) (string, error) {
	reply, err := c.rdb.Info(ctx, "all").Result()
	if err != nil {
		return "", fmt.Errorf("INFO all: %w", err)
	}

	if c.server == "" {
		server, version, err := identifyServer(reply)
		if err != nil {
			return "", fmt.Errorf("identify the server: %w", err)
		}
		c.server = server
		c.Debugf("server '%s', version '%s'", server, version)
	}
	return reply, nil
}

// measurePings returns the round-trip times of the PINGs that were answered.
func (c *Collector) measurePings(ctx context.Context) []time.Duration {
	var latencies []time.Duration
	for range c.PingSamples {
		if ctx.Err() != nil {
			break
		}
		start := time.Now()
		if err := c.rdb.Ping(ctx).Err(); err != nil {
			c.Debugf("PING: %v", err)
			continue
		}
		latencies = append(latencies, time.Since(start))
	}
	return latencies
}

// noteFeatures records that the server uses append-only files or is a replica. Servers without them can still report
// their fields, and those values mean nothing.
func (c *Collector) noteFeatures(info *serverInfo) {
	if info.fields["aof_enabled"] == "1" {
		c.usedAOF = true
	}
	if _, ok := info.number("master_last_io_seconds_ago"); ok {
		c.wasReplica = true
	}
}
