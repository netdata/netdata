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

func (c *Collector) openConnection(ctx context.Context) error {
	cfg, err := mysqldsn.Parse(c.DSN)
	if err != nil {
		return fmt.Errorf("error on opening a connection with the proxysql instance: %w", err)
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return fmt.Errorf("error on opening a connection with the proxysql instance: %w", err)
	}
	db := sql.OpenDB(connector)

	db.SetConnMaxLifetime(10 * time.Minute)

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("error on pinging the proxysql instance: %w", err)
	}

	c.dbMu.Lock()
	c.db = db
	c.dbMu.Unlock()
	return nil
}

func (c *Collector) checkVersion(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var version string
	if err := c.db.QueryRowContext(ctx, queryVersion).Scan(&version); err != nil {
		c.Warningf("error on querying version: %v", err)
	} else {
		c.Debugf("connected to ProxySQL version: %s", version)
	}
}
