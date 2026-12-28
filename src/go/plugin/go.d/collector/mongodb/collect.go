// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"context"
	"fmt"
)

// snapshot is what one collection read. A nil field was not read: the command does not apply to this server, or
// an earlier command failed.
type snapshot struct {
	status            *documentServerStatus
	databases         map[string]*documentDBStats
	databasesComplete bool // every selected database is in databases
	replicaSet        *documentReplSetStatus
	sharding          shardingSnapshot
}

// readSnapshot stops at the first error and returns what it read until then. Check needs every command to succeed,
// while Collect can still publish the part before the error.
func (c *Collector) readSnapshot(ctx context.Context) (snapshot, error) {
	var s snapshot

	if err := ctx.Err(); err != nil {
		return s, err
	}
	if err := c.conn.connect(ctx, c.URI, c.Timeout.Duration()); err != nil {
		return s, fmt.Errorf("init mongo conn: %w", err)
	}

	status, err := c.conn.serverStatus(ctx)
	if err != nil {
		return s, fmt.Errorf("serverStatus command failed: %w", err)
	}
	s.status = status

	if c.dbSelector != nil {
		if err := c.collectDatabases(ctx, &s); err != nil {
			return s, err
		}
	}

	if status.Repl != nil {
		if s.replicaSet, err = c.conn.replSetGetStatus(ctx); err != nil {
			return s, fmt.Errorf("replSetGetStatus command failed: %w", err)
		}
	}

	if status.isMongos() {
		if err := c.collectSharding(ctx, &s.sharding); err != nil {
			return s, err
		}
	}

	return s, ctx.Err()
}
