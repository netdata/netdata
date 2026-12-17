// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mssqldsn"
)

// ensureConnection connects the metrics pool and reads the server properties once.
func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db == nil {
		db, err := c.openConnection(ctx)
		if err != nil {
			return err
		}
		c.db = db
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := c.ensureServerInfo(ctx, c.db); err != nil {
		return fmt.Errorf("failed to query version: %w", err)
	}
	return nil
}

func (c *Collector) openConnection(ctx context.Context) (*sql.DB, error) {
	db, err := c.newConnectionPool()
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error pinging database: %w", err)
	}
	return db, nil
}

// newConnectionPool configures a single-connection pool without dialing. Metrics ping it
// under the metrics timeout; Functions connect lazily under their own request contexts.
func (c *Collector) newConnectionPool() (*sql.DB, error) {
	connector, err := mssqldsn.OpenConnector(sqladapter.MSSQLDriverName, c.DSN, c.CloudAuth)
	if err != nil {
		return nil, fmt.Errorf("error opening connection: %w", err)
	}

	db := sql.OpenDB(limitedConnector{
		Connector: connector,
		timeout:   c.Timeout.Duration(),
	})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	return db, nil
}

// limitedConnector limits a connection attempt that has no deadline. When an attempt fails while another request waits,
// database/sql connects again with the context of the pool. If the server accepts that attempt and does not answer, it
// would keep the only connection. An attempt with the deadline of a request keeps it: a Function timeout can be longer
// than the job timeout.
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
