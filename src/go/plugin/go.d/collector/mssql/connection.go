// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mssqldsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlpool"
)

// applicationName is what SQL Server shows for the connections of Netdata when the DSN has no name.
const applicationName = "Netdata"

var errConnectionLost = errors.New("the connection is lost")

// metricsConn is the connection of one check or cycle. All its queries go to the same server: the pool would replace a
// lost connection between two queries, and behind a listener the new one can reach another server.
type metricsConn struct {
	*sql.Conn
	lost error // the timeout or network error after which the connection cannot be used
}

// usable asks the driver, which gives up a connection after a timeout or a network error.
func (c *metricsConn) usable() bool {
	return c.Raw(func(conn any) error {
		if v, ok := conn.(driver.Validator); ok && !v.IsValid() {
			return driver.ErrBadConn
		}
		return nil
	}) == nil
}

// connect reserves the connection of the metrics pool until disconnect.
func (c *Collector) connect(ctx context.Context) error {
	if err := c.ensureConnection(ctx); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	conn, err := c.db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("error connecting to database: %w", err)
	}
	c.conn = &metricsConn{Conn: conn}
	return nil
}

func (c *Collector) disconnect() {
	_ = c.conn.Close() // returns it to the pool
	c.conn = nil
}

// ensureConnection connects the metrics pool on the first check or poll.
func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db != nil {
		return nil
	}
	db, err := c.newConnectionPool()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("error pinging database: %w", err)
	}
	c.db = db
	return nil
}

// newConnectionPool configures a single-connection pool without dialing. Metrics ping it
// under the metrics timeout; Functions connect lazily under their own request contexts.
func (c *Collector) newConnectionPool() (*sql.DB, error) {
	dsn := mssqldsn.WithAppName(c.DSN, applicationName)
	connector, err := mssqldsn.OpenConnector(sqladapter.MSSQLDriverName, dsn, c.CloudAuth)
	if err != nil {
		return nil, fmt.Errorf("error opening connection: %w", err)
	}
	return sqlpool.OpenSingle(connector, c.Timeout.Duration()), nil
}
