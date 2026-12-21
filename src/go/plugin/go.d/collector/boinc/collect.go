// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"context"
	"fmt"
	"net"
)

func (c *Collector) readResults(ctx context.Context) ([]boincReplyResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn == nil {
		conn, err := c.establishConn()
		if err != nil {
			return nil, err
		}
		c.conn = conn
	}

	results, err := c.conn.getResults()
	if err != nil {
		c.Cleanup(ctx)
		return nil, fmt.Errorf("failed to get results: %w", err)
	}
	return results, ctx.Err()
}

func (c *Collector) establishConn() (boincConn, error) {
	conn := c.newConn(c.Config, c.Logger)

	if err := conn.connect(); err != nil {
		return nil, fmt.Errorf("failed to establish connection: %w", err)
	}

	if host, _, err := net.SplitHostPort(c.Address); err == nil {
		// for the commands we use, authentication is only required for remote connections
		ip := net.ParseIP(host)
		if host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return conn, nil
		}
	}

	if err := conn.authenticate(); err != nil {
		conn.disconnect()
		return nil, fmt.Errorf("failed to authenticate: %w", err)
	}

	return conn, nil
}
