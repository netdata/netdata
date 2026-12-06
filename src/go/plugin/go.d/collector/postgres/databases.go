// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"time"
)

const (
	connErrMax = 3
	// Repeated per-database and pg_stat_statements query failures are logged at most once per window.
	queryWarningEvery = 5 * time.Minute
)

// secondaryDB is the pool of one database matched by collect_databases_matching, other than the DSN's database.
type secondaryDB struct {
	db         *sql.DB
	connErrors int
	// retryAt delays the next connection attempt after the server refused one because of a connection limit.
	retryAt time.Time
}

func (c *Collector) refreshSecondaryDatabases() error {
	q := queryConnectableDatabases()

	var dbs []string
	err := c.queryRows(q, func(_, value string, _ bool) {
		if c.dbSelector.MatchString(value) {
			dbs = append(dbs, value)
		}
	})
	if err != nil {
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

		if conn.db != nil || conn.connErrors >= connErrMax || time.Now().Before(conn.retryAt) {
			continue
		}

		db, err := c.openSecondaryConnection(dbname)
		if err != nil {
			if connectionLimitReached(err) {
				// A limit of the role, the database or the server, which can lift: try again later, never give up.
				conn.retryAt = time.Now().Add(refusedConnRetryInterval)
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

func (c *Collector) queryEachDatabase(operation string, query func(*sql.DB) error) {
	c.forEachDatabase(func(name string, db *sql.DB) {
		if err := query(db); err != nil {
			c.warnDatabaseQuery(operation, name, err)
		}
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
