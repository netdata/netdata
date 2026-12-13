// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"time"
)

const slowQueriesInterval = 5 * time.Minute

// slowQueryInterval is how often the slow queries (bloat and column statistics) run: every slowQueriesInterval, or
// every cycle when the update interval is longer.
func (c *Collector) slowQueryInterval() time.Duration {
	return max(slowQueriesInterval, c.updateInterval())
}

const (
	pgVersion94 = 9_04_00
	pgVersion10 = 10_00_00
	pgVersion11 = 11_00_00
	pgVersion14 = 14_00_00
	pgVersion15 = 15_00_00
	pgVersion17 = 17_00_00
)

// collect queries the server and updates the collector state; writeMetrics publishes that state. It fails when the
// connection fails, when the first read of the server facts fails, or when a second query times out in one collection;
// a collection query that fails on its own is skipped for a while (runQuery).
func (c *Collector) collect() error {
	if c.db == nil {
		db, err := c.openPrimaryConnection()
		if err != nil {
			return err
		}
		c.db = db
		c.functionConns.metrics.Store(db)
	}

	now := c.now()
	c.resetMetrics()

	if err := c.readServerFacts(now); err != nil {
		return err
	}

	if err := c.recheckSettings(now); err != nil {
		return err
	}

	if err := c.collectServerMetrics(now); err != nil {
		return err
	}
	if err := c.collectReplication(now); err != nil {
		return err
	}
	if err := c.collectDatabases(now); err != nil {
		return err
	}
	if c.dbSelector != nil {
		if err := c.refreshSecondaryDatabases(now); err != nil {
			return err
		}
	}
	c.refreshRelations(now)
	c.collectTables(now)
	c.collectIndexes(now)

	if now.Sub(c.slowQueriesTime) > slowQueriesInterval {
		c.slowQueriesTime = now
		c.collectBloat(now)
		c.collectNullColumns(now)
	}

	c.deriveMetrics()

	return nil
}
