// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
	"strconv"
	"time"
)

// serverInfo holds what collection knows about the server: the version, role attributes and recovery state, read
// once per job, and when the connection and lock settings were last checked.
type serverInfo struct {
	version           int
	superUser         *bool
	canExecutePgLsDir *bool
	inRecovery        *bool
	settingsCheckedAt time.Time
}

const recheckSettingsInterval = 30 * time.Minute

func (c *Collector) readServerVersion() (int, error) {
	q := queryServerVersion()

	var s string
	if err := c.queryRow(q, &s); err != nil {
		return 0, err
	}

	return strconv.Atoi(s)
}

func (c *Collector) readIsSuperUser() (bool, error) {
	q := queryIsSuperUser()

	var v bool
	if err := c.queryRow(q, &v); err != nil {
		return false, err
	}

	return v, nil
}

func (c *Collector) readCanExecutePgLsDir() (bool, error) {
	q := queryCanExecutePgLsDir()

	var v bool
	if err := c.queryRow(q, &v); err != nil {
		return false, err
	}

	return v, nil
}

func (c *Collector) readIsInRecovery() (bool, error) {
	q := queryIsInRecovery()

	var v bool
	if err := c.queryRow(q, &v); err != nil {
		return false, err
	}

	return v, nil
}

func (c *Collector) readMaxConnections() (int64, error) {
	q := querySettingsMaxConnections()

	var s string
	if err := c.queryRow(q, &s); err != nil {
		return 0, err
	}

	return strconv.ParseInt(s, 10, 64)
}

func (c *Collector) readMaxLocksHeld() (int64, error) {
	q := querySettingsMaxLocksHeld()

	var s string
	if err := c.queryRow(q, &s); err != nil {
		return 0, err
	}

	return strconv.ParseInt(s, 10, 64)
}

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
		ver, err := c.readServerVersion()
		if err != nil {
			return fmt.Errorf("querying server version error: %v", err)
		}
		c.server.version = ver
		c.Debugf("connected to PostgreSQL v%d", c.server.version)
	}

	if c.server.superUser == nil {
		v, err := c.readIsSuperUser()
		if err != nil {
			return fmt.Errorf("querying is super user error: %v", err)
		}
		c.server.superUser = &v
		c.Debugf("connected as super user: %v", *c.server.superUser)
	}

	if c.server.canExecutePgLsDir == nil && c.server.version >= pgVersion10 {
		v, err := c.readCanExecutePgLsDir()
		if err != nil {
			return fmt.Errorf("querying can execute pg_ls_dir() error: %v", err)
		}
		c.server.canExecutePgLsDir = &v
		c.Debugf("can execute pg_ls_dir(): %v", *c.server.canExecutePgLsDir)
	}

	if c.server.inRecovery == nil {
		v, err := c.readIsInRecovery()
		if err != nil {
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

	return nil
}
