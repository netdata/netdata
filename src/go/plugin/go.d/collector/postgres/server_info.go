// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
	"strconv"
	"time"
)

// serverInfo holds what collection knows about the server: the version, role attributes and recovery state, read
// once per job, and the connection and lock settings with the time they were last checked.
type serverInfo struct {
	version           int
	superUser         *bool
	canExecutePgLsDir *bool
	inRecovery        *bool

	settingsCheckedAt time.Time
	maxConnections    int64 // max_connections less superuser_reserved_connections
	maxLocksHeld      int64 // lock table capacity
}

const recheckSettingsInterval = 30 * time.Minute

func (c *Collector) isSuperUser() bool { return c.server.superUser != nil && *c.server.superUser }

func (c *Collector) canQueryReplicationSlotFiles() bool {
	return c.isSuperUser() || (c.server.canExecutePgLsDir != nil && *c.server.canExecutePgLsDir)
}

func (c *Collector) isInRecovery() bool { return c.server.inRecovery != nil && *c.server.inRecovery }

func queryServerVersion() string {
	return "SHOW server_version_num;"
}

func queryIsSuperUser() string {
	return "SELECT current_setting('is_superuser') = 'on' AS is_superuser;"
}

func queryCanExecutePgLsDir() string {
	return "SELECT has_function_privilege(current_user, 'pg_catalog.pg_ls_dir(text)', 'EXECUTE');"
}

func queryIsInRecovery() string {
	return "SELECT pg_is_in_recovery();"
}

func querySettingsMaxConnections() string {
	return "SELECT current_setting('max_connections')::INT - current_setting('superuser_reserved_connections')::INT;"
}

func querySettingsMaxLocksHeld() string {
	return `
SELECT current_setting('max_locks_per_transaction')::INT *
       (current_setting('max_connections')::INT + current_setting('max_prepared_transactions')::INT);
`
}

// readServerFacts reads each server fact once per job.
func (c *Collector) readServerFacts() error {
	if c.server.version == 0 {
		var s string
		err := c.queryRow(queryServerVersion(), &s)
		var ver int
		if err == nil {
			ver, err = strconv.Atoi(s)
		}
		if err != nil {
			return fmt.Errorf("querying server version error: %v", err)
		}
		c.server.version = ver
		c.Debugf("connected to PostgreSQL v%d", c.server.version)
	}

	if c.server.superUser == nil {
		var v bool
		if err := c.queryRow(queryIsSuperUser(), &v); err != nil {
			return fmt.Errorf("querying is super user error: %v", err)
		}
		c.server.superUser = &v
		c.Debugf("connected as super user: %v", *c.server.superUser)
	}

	if c.server.canExecutePgLsDir == nil && c.server.version >= pgVersion10 {
		var v bool
		if err := c.queryRow(queryCanExecutePgLsDir(), &v); err != nil {
			return fmt.Errorf("querying can execute pg_ls_dir() error: %v", err)
		}
		c.server.canExecutePgLsDir = &v
		c.Debugf("can execute pg_ls_dir(): %v", *c.server.canExecutePgLsDir)
	}

	if c.server.inRecovery == nil {
		var v bool
		if err := c.queryRow(queryIsInRecovery(), &v); err != nil {
			return fmt.Errorf("querying recovery status error: %v", err)
		}
		c.server.inRecovery = &v
		c.Debugf("the instance is in recovery mode: %v", *c.server.inRecovery)
	}

	return nil
}

// recheckSettings rereads the connection limit and the lock table capacity every recheckSettingsInterval.
func (c *Collector) recheckSettings(now time.Time) error {
	if now.Sub(c.server.settingsCheckedAt) > recheckSettingsInterval {
		c.server.settingsCheckedAt = now
		maxConn, err := c.queryInt(querySettingsMaxConnections())
		if err != nil {
			return fmt.Errorf("querying settings max connections error: %v", err)
		}
		c.server.maxConnections = maxConn

		maxLocks, err := c.queryInt(querySettingsMaxLocksHeld())
		if err != nil {
			return fmt.Errorf("querying settings max locks held error: %v", err)
		}
		c.server.maxLocksHeld = maxLocks
	}

	return nil
}

// queryInt reads the integer that a one-value query returns.
func (c *Collector) queryInt(query string) (int64, error) {
	var s string
	if err := c.queryRow(query, &s); err != nil {
		return 0, err
	}
	return strconv.ParseInt(s, 10, 64)
}
