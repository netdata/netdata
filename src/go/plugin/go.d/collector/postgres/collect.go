// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"time"
)

const (
	recheckSettingsInterval = 30 * time.Minute
	slowQueriesInterval     = 5 * time.Minute
)

const (
	pgVersion94 = 9_04_00
	pgVersion10 = 10_00_00
	pgVersion11 = 11_00_00
	pgVersion14 = 14_00_00
	pgVersion15 = 15_00_00
	pgVersion17 = 17_00_00
)

// collect queries the server and updates the collector state; writeMetrics publishes that state.
func (c *Collector) collect() error {
	if c.db == nil {
		db, err := c.openPrimaryConnection()
		if err != nil {
			return err
		}
		c.db = db
		c.metricsDB.Store(db)
	}

	if err := c.readServerFacts(); err != nil {
		return err
	}

	now := time.Now()

	if err := c.recheckSettings(now); err != nil {
		return err
	}

	c.resetMetrics()

	if err := c.collectServerMetrics(); err != nil {
		return err
	}
	if err := c.collectReplication(); err != nil {
		return err
	}
	if err := c.collectDatabases(); err != nil {
		return err
	}
	if c.dbSelector != nil {
		if err := c.refreshSecondaryDatabases(); err != nil {
			return err
		}
	}
	c.refreshRelations(now)
	c.collectTables()
	c.collectIndexes()

	if now.Sub(c.slowQueriesTime) > slowQueriesInterval {
		c.slowQueriesTime = now
		c.collectBloat()
		c.collectNullColumns()
	}

	c.deriveMetrics()

	return nil
}
