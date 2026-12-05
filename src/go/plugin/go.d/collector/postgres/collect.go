// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
	"time"
)

const (
	pgVersion94 = 9_04_00
	pgVersion10 = 10_00_00
	pgVersion11 = 11_00_00
	pgVersion13 = 13_00_00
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

	if c.pgVersion == 0 {
		ver, err := c.readServerVersion()
		if err != nil {
			return fmt.Errorf("querying server version error: %v", err)
		}
		c.pgVersion = ver
		c.Debugf("connected to PostgreSQL v%d", c.pgVersion)
	}

	if c.superUser == nil {
		v, err := c.readIsSuperUser()
		if err != nil {
			return fmt.Errorf("querying is super user error: %v", err)
		}
		c.superUser = &v
		c.Debugf("connected as super user: %v", *c.superUser)
	}

	if c.canExecutePgLsDir == nil && c.pgVersion >= pgVersion10 {
		v, err := c.readCanExecutePgLsDir()
		if err != nil {
			return fmt.Errorf("querying can execute pg_ls_dir() error: %v", err)
		}
		c.canExecutePgLsDir = &v
		c.Debugf("can execute pg_ls_dir(): %v", *c.canExecutePgLsDir)
	}

	if c.inRecovery == nil {
		v, err := c.readIsInRecovery()
		if err != nil {
			return fmt.Errorf("querying recovery status error: %v", err)
		}
		c.inRecovery = &v
		c.Debugf("the instance is in recovery mode: %v", *c.inRecovery)
	}

	now := time.Now()

	if now.Sub(c.recheckSettingsTime) > c.recheckSettingsEvery {
		c.recheckSettingsTime = now
		maxConn, err := c.readMaxConnections()
		if err != nil {
			return fmt.Errorf("querying settings max connections error: %v", err)
		}
		c.mx.maxConnections = maxConn

		maxLocks, err := c.readMaxLocksHeld()
		if err != nil {
			return fmt.Errorf("querying settings max locks held error: %v", err)
		}
		c.mx.maxLocksHeld = maxLocks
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
	if err := c.collectTables(); err != nil {
		return err
	}
	if err := c.collectIndexes(); err != nil {
		return err
	}

	if now.Sub(c.slowQueriesTime) > c.slowQueriesEvery {
		c.slowQueriesTime = now
		if err := c.collectBloat(); err != nil {
			return err
		}
		if err := c.collectNullColumns(); err != nil {
			return err
		}
	}

	c.deriveMetrics()

	return nil
}
