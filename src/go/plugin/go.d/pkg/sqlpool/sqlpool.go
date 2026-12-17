// SPDX-License-Identifier: GPL-3.0-or-later

// Package sqlpool opens the database/sql pools that collectors use.
package sqlpool

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"
)

const connMaxLifetime = 10 * time.Minute

// OpenSingle opens a pool of one connection without dialing. connectTimeout limits the connection attempts that have no
// deadline, and must be positive.
func OpenSingle(connector driver.Connector, connectTimeout time.Duration) *sql.DB {
	db := sql.OpenDB(limitedConnector{Connector: connector, timeout: connectTimeout})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(connMaxLifetime)
	return db
}

// limitedConnector limits the attempts that database/sql makes with its own context, which has no deadline. It makes
// them when an attempt fails or a connection ends while a request waits. If the server accepts such an attempt and does
// not answer, the attempt would keep the only connection, and every later request would time out.
//
// An attempt with the deadline of a request keeps it: a Function can have a longer timeout than the job.
type limitedConnector struct {
	driver.Connector
	timeout time.Duration
}

func (c limitedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	return c.Connector.Connect(ctx)
}
