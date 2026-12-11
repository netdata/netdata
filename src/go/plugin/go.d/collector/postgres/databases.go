// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"time"
)

const (
	connErrMax = 3
	// Repeated failures of a collection query are logged at most once per window.
	queryWarningEvery = 5 * time.Minute
)

// secondaryDB is the pool of one database matched by collect_databases_matching, other than the DSN's database.
type secondaryDB struct {
	db         *sql.DB
	connErrors int
	// retryAt delays the next connection attempt after the server refused one because of a connection limit.
	retryAt time.Time
}

// refreshSecondaryDatabases opens the databases collect_databases_matching selects and closes those gone. While the
// listing fails, the databases collected so far stay.
func (c *Collector) refreshSecondaryDatabases(now time.Time) error {
	q := queryConnectableDatabases()

	var dbs []string
	err := c.runQuery(now, opConnectableDatabases, func() error {
		return c.queryRows(q, func(_, value string, _ bool) {
			if c.dbSelector.MatchString(value) {
				dbs = append(dbs, value)
			}
		})
	})
	if err != nil || !c.queries.ok[opConnectableDatabases] {
		return err
	}

	seen := make(map[string]bool, len(dbs))

	for _, dbname := range dbs {
		seen[dbname] = true

		conn, ok := c.secondaryDBs[dbname]
		if !ok {
			conn = &secondaryDB{}
			c.secondaryDBs[dbname] = conn
		}

		if conn.db != nil || conn.connErrors >= connErrMax || now.Before(conn.retryAt) {
			continue
		}

		db, err := c.openSecondaryConnection(dbname)
		if err != nil {
			if connectionLimitReached(err) {
				// A limit of the role, the database or the server, which can lift: try again later, never give up.
				conn.retryAt = now.Add(refusedConnRetryInterval)
				c.Warningf("%v; trying again in %s", err, refusedConnRetryInterval)
				continue
			}
			c.Warning(err)
			conn.connErrors++
			continue
		}

		conn.db = db
	}

	for dbname, conn := range c.secondaryDBs {
		if seen[dbname] {
			continue
		}
		c.removeSecondaryDatabase(dbname, conn)
	}

	return nil
}

func (c *Collector) removeSecondaryDatabase(dbname string, conn *secondaryDB) {
	delete(c.secondaryDBs, dbname)
	c.queries.forgetDatabase(dbname)
	if conn.db != nil {
		c.retireDatabaseRelations(conn.db)
		_ = conn.db.Close()
	}
}

// forEachDatabase passes an empty name for the DSN database.
func (c *Collector) forEachDatabase(fn func(name string, db *sql.DB)) {
	fn("", c.db)
	for name, conn := range c.secondaryDBs {
		if conn.db != nil {
			fn(name, conn.db)
		}
	}
}

func (c *Collector) warnDatabaseQuery(operation, dbname string, err error) {
	target := "the DSN database"
	if dbname != "" {
		target = "database '" + dbname + "'"
	}
	c.Limit("postgres:"+operation+":"+dbname, 1, queryWarningEvery).
		Warningf("querying PostgreSQL %s in %s: %v", operation, target, err)
}

// queryEachDatabase runs a per-database query in every collected database (runDatabaseQuery).
func (c *Collector) queryEachDatabase(now time.Time, op operation, interval time.Duration, query func(*sql.DB) error) {
	c.forEachDatabase(func(name string, db *sql.DB) {
		c.runDatabaseQuery(now, op, interval, name, func() error { return query(db) })
	})
}

func queryConnectableDatabases() string {
	return `
SELECT datname
FROM pg_database
WHERE datallowconn = true
  AND datistemplate = false
  AND datname != current_database()
  AND has_database_privilege((SELECT CURRENT_USER), datname, 'connect');
`
}
