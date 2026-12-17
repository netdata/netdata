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
	return sqlpool.OpenSingle(connector, c.Timeout.Duration()), nil
}
