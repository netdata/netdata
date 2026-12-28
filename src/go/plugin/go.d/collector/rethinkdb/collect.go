// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

func (c *Collector) collect(ctx context.Context) error {
	servers, err := c.queryServers(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(servers)
	return nil
}

// queryServers reads the statistics of every server in the cluster.
func (c *Collector) queryServers(ctx context.Context) ([]serverStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conn, err := c.ensureConn()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	rows, err := conn.readSystemTable(ctx, "stats")
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("the stats table is empty")
	}
	return parseServerStats(rows)
}

// parseServerStats returns the rows that describe a server. The others describe the cluster and the tables.
func parseServerStats(rows [][]byte) ([]serverStats, error) {
	var servers []serverStats
	for _, row := range rows {
		var stats serverStats
		if err := json.Unmarshal(row, &stats); err != nil {
			return nil, fmt.Errorf("parse a row of the stats table: %w", err)
		}
		if stats.ID.kind() == "" {
			return nil, errors.New("a row of the stats table has no id")
		}
		if stats.ID.kind() != statsKindServer {
			continue
		}
		if stats.ID.uuid() == "" {
			return nil, errors.New("a server in the stats table has no UUID")
		}
		servers = append(servers, stats)
	}
	return servers, nil
}

// ensureConn connects on the first poll. The connection then stays open for the life of the job.
func (c *Collector) ensureConn() (dbConn, error) {
	if conn := c.currentConn(); conn != nil {
		return conn, nil
	}
	conn, err := c.connect(c.Config)
	if err != nil {
		return nil, err
	}

	c.connMu.Lock()
	defer c.connMu.Unlock()
	c.conn = conn
	return conn, nil
}

// currentConn returns nil while the job is not connected.
func (c *Collector) currentConn() dbConn {
	c.connMu.Lock()
	defer c.connMu.Unlock()
	return c.conn
}

func (c *Collector) closeConn() error {
	c.connMu.Lock()
	conn := c.conn
	c.conn = nil
	c.connMu.Unlock()

	if conn == nil {
		return nil
	}
	return conn.close()
}
