// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import "context"

// collect reads all SHOW commands. A failure of one of them fails the poll.
func (c *Collector) collect(ctx context.Context) (*snapshot, error) {
	if err := c.ensureConnection(ctx); err != nil {
		return nil, err
	}

	s := &snapshot{
		databases: make(map[string]*databaseSnapshot),
	}
	for _, read := range []func(context.Context, *snapshot) error{
		c.readConfig,
		c.readDatabases,
		c.readStats,
		c.readPools,
	} {
		if err := read(ctx, s); err != nil {
			return nil, err
		}
	}

	// A canceled poll is discarded, so it must not replace the remembered names.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.restorePostgresNames(s)

	return s, nil
}

// restorePostgresNames names the PostgreSQL database of PgBouncer databases that SHOW DATABASES does not list.
// PgBouncer leaves out an unused database that a client opened through the "*" entry, but SHOW STATS and SHOW POOLS
// report it until autodb_idle_timeout, one hour by default.
func (c *Collector) restorePostgresNames(s *snapshot) {
	names := make(map[string]string, len(s.databases))
	for name, db := range s.databases {
		if db.postgresName == "" {
			db.postgresName = c.postgresNames[name]
		}
		names[name] = db.postgresName
	}
	c.postgresNames = names
}
