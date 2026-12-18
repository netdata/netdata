// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mysqldsn"
)

// ensureConnection opens the connection pool when the job has none and logs the ProxySQL version once.
func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db == nil {
		db, err := c.openConnection(ctx)
		if err != nil {
			return err
		}
		c.dbMu.Lock()
		c.db = db
		c.dbMu.Unlock()
	}
	if !c.versionChecked {
		c.logVersion(ctx)
		c.versionChecked = true
	}
	return nil
}

// openConnection opens a pool for the admin interface and checks that it accepts the job's user.
func (c *Collector) openConnection(ctx context.Context) (*sql.DB, error) {
	cfg, err := mysqldsn.Parse(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse 'dsn': %w", err)
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, fmt.Errorf("parse 'dsn': %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetConnMaxLifetime(10 * time.Minute)

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect to ProxySQL: %w", err)
	}
	return db, nil
}

// logVersion logs the ProxySQL version for debugging. Collection does not depend on it.
func (c *Collector) logVersion(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var version string
	if err := c.db.QueryRowContext(ctx, queryVersion).Scan(&version); err != nil {
		c.Warningf("query the ProxySQL version: %v", err)
		return
	}
	c.Debugf("connected to ProxySQL version %s", version)
}
