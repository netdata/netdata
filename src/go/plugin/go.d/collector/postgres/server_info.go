// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"fmt"
	"strconv"
	"time"
)

// serverFacts is what collection needs to know about the server to choose its queries.
type serverFacts struct {
	version           int  // server_version_num; 0 until the first read
	superUser         bool // the session's role is a superuser
	canExecutePgLsDir bool // the role has EXECUTE on pg_ls_dir()
	inRecovery        bool // the server is a standby
}

// serverInfo holds what collection knows about the server: its facts, read every cycle, and the connection and lock
// settings with the time they were last checked.
type serverInfo struct {
	serverFacts

	settingsCheckedAt time.Time
	maxConnections    int64 // max_connections less superuser_reserved_connections
	maxLocksHeld      int64 // lock table capacity
}

const recheckSettingsInterval = 30 * time.Minute

// canQueryReplicationSlotFiles reports whether pg_ls_dir() lists the slot directories for this role. PostgreSQL 10
// grants EXECUTE on it to PUBLIC but refuses non-superusers inside the function; PostgreSQL 11 and later honor the
// grant.
func (c *Collector) canQueryReplicationSlotFiles() bool {
	return c.server.superUser || (c.server.version >= pgVersion11 && c.server.canExecutePgLsDir)
}

func queryServerFacts() string {
	return `
SELECT current_setting('server_version_num')::int                                       AS version,
       current_setting('is_superuser') = 'on'                                           AS superuser,
       has_function_privilege(current_user, 'pg_catalog.pg_ls_dir(text)', 'EXECUTE') AS pg_ls_dir,
       pg_is_in_recovery()                                                              AS in_recovery;
`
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

// readServerFacts reads the server facts every cycle: the pool reconnects on its own, so a failover, a promotion or an
// in-place upgrade behind the same address changes them during the job. Collection cannot choose its queries without
// facts, so a failed first read fails the cycle; a later failure follows runQuery and keeps the facts read before.
func (c *Collector) readServerFacts(now time.Time) error {
	if c.server.version == 0 {
		if err := c.queryServerFacts(); err != nil {
			return fmt.Errorf("querying PostgreSQL %s: %v", opServerFacts, err)
		}
		return nil
	}
	return c.runQuery(now, opServerFacts, c.queryServerFacts)
}

func (c *Collector) queryServerFacts() error {
	var f serverFacts
	if err := c.queryRow(queryServerFacts(), &f.version, &f.superUser, &f.canExecutePgLsDir, &f.inRecovery); err != nil {
		return err
	}
	switch prev := c.server.serverFacts; {
	case prev.version == 0:
		c.Debugf("connected to PostgreSQL v%d (superuser: %v, can execute pg_ls_dir(): %v, in recovery: %v)",
			f.version, f.superUser, f.canExecutePgLsDir, f.inRecovery)
	case prev != f:
		c.Infof("PostgreSQL server changed: version %d -> %d, superuser %v -> %v, can execute pg_ls_dir() %v -> %v, "+
			"in recovery %v -> %v", prev.version, f.version, prev.superUser, f.superUser,
			prev.canExecutePgLsDir, f.canExecutePgLsDir, prev.inRecovery, f.inRecovery)
		// The server behind the address may be another one: read its settings in this cycle.
		c.server.settingsCheckedAt = time.Time{}
	}
	c.server.serverFacts = f
	return nil
}

// recheckSettings rereads the connection limit and the lock table capacity every recheckSettingsInterval. Until
// both reads succeed it tries again whenever the failing read is due. A failed read keeps the value read before; a
// setting never read is 0, and the metrics derived from it are not written.
func (c *Collector) recheckSettings(now time.Time) error {
	if now.Sub(c.server.settingsCheckedAt) <= recheckSettingsInterval {
		return nil
	}
	readSetting := func(query string, dest *int64) func() error {
		return func() error {
			v, err := c.queryInt(query)
			if err == nil {
				*dest = v
			}
			return err
		}
	}
	err := c.runQueries(now, []collectionQuery{
		{opMaxConnections, readSetting(querySettingsMaxConnections(), &c.server.maxConnections), true},
		{opMaxLocksHeld, readSetting(querySettingsMaxLocksHeld(), &c.server.maxLocksHeld), true},
	})
	if err != nil {
		return err
	}
	if c.queries.ok[opMaxConnections] && c.queries.ok[opMaxLocksHeld] {
		c.server.settingsCheckedAt = now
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
