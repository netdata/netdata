// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mssqldsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlpool"
)

// applicationName is what SQL Server shows for the connections of Netdata when the DSN has no name.
const applicationName = "Netdata"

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
