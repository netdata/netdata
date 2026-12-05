// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"strconv"
)

func (c *Collector) doQueryServerVersion() (int, error) {
	q := queryServerVersion()

	var s string
	if err := c.doQueryRow(q, &s); err != nil {
		return 0, err
	}

	return strconv.Atoi(s)
}

func (c *Collector) doQueryIsSuperUser() (bool, error) {
	q := queryIsSuperUser()

	var v bool
	if err := c.doQueryRow(q, &v); err != nil {
		return false, err
	}

	return v, nil
}

func (c *Collector) doQueryCanExecutePgLsDir() (bool, error) {
	q := queryCanExecutePgLsDir()

	var v bool
	if err := c.doQueryRow(q, &v); err != nil {
		return false, err
	}

	return v, nil
}

func (c *Collector) doQueryPGIsInRecovery() (bool, error) {
	q := queryPGIsInRecovery()

	var v bool
	if err := c.doQueryRow(q, &v); err != nil {
		return false, err
	}

	return v, nil
}

func (c *Collector) doQuerySettingsMaxConnections() (int64, error) {
	q := querySettingsMaxConnections()

	var s string
	if err := c.doQueryRow(q, &s); err != nil {
		return 0, err
	}

	return strconv.ParseInt(s, 10, 64)
}

func (c *Collector) doQuerySettingsMaxLocksHeld() (int64, error) {
	q := querySettingsMaxLocksHeld()

	var s string
	if err := c.doQueryRow(q, &s); err != nil {
		return 0, err
	}

	return strconv.ParseInt(s, 10, 64)
}

func (c *Collector) isSuperUser() bool { return c.superUser != nil && *c.superUser }

func (c *Collector) canQueryReplicationSlotFiles() bool {
	return c.isSuperUser() || (c.canExecutePgLsDir != nil && *c.canExecutePgLsDir)
}

func (c *Collector) isPGInRecovery() bool { return c.pgIsInRecovery != nil && *c.pgIsInRecovery }

func queryServerVersion() string {
	return "SHOW server_version_num;"
}

func queryIsSuperUser() string {
	return "SELECT current_setting('is_superuser') = 'on' AS is_superuser;"
}

func queryCanExecutePgLsDir() string {
	return "SELECT has_function_privilege(current_user, 'pg_catalog.pg_ls_dir(text)', 'EXECUTE');"
}

func queryPGIsInRecovery() string {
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
