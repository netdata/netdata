// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mssqldsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/mysqldsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/oracledsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
)

// ensureConnection connects on first use. The pool then serves the job and its Functions
// until Cleanup.
func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db != nil {
		return nil
	}

	db, err := c.openDB()
	if err != nil {
		return fmt.Errorf("open %s connection: %w", c.Driver, err)
	}
	db.SetConnMaxLifetime(10 * time.Minute)

	ctx, cancel := withTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("connect to %s: %w", c.Driver, err)
	}
	c.db = db
	return nil
}

// openDB prepares the pool without connecting. The DSN packages keep the password out of its errors, also out of those
// of later connections, which a query or a Function can get.
func (c *Collector) openDB() (*sql.DB, error) {
	switch c.Driver {
	case driverMySQL:
		return openMySQL(c.DSN)
	case driverPostgres:
		return c.openPostgres()
	case driverOracle:
		return openOracle(c.DSN)
	default:
		return c.openSQLServer()
	}
}

func openMySQL(dsn string) (*sql.DB, error) {
	cfg, err := mysqldsn.Parse(dsn)
	if err != nil {
		return nil, err
	}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

func (c *Collector) openPostgres() (*sql.DB, error) {
	if c.CloudAuth.IsEnabled() {
		return c.openAzurePostgres()
	}
	connector, err := pgdsn.OpenConnector(c.DSN)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

func (c *Collector) openAzurePostgres() (*sql.DB, error) {
	cfg, err := pgdsn.ParseConfig(c.DSN)
	if err != nil {
		return nil, err
	}
	connector := stdlib.GetConnector(*cfg, stdlib.OptionBeforeConnect(c.setAzureToken))
	return sql.OpenDB(pgdsn.SafeConnector(connector)), nil
}

// setAzureToken gives every new connection a current token. Tokens expire, the pool does not.
func (c *Collector) setAzureToken(ctx context.Context, cfg *pgx.ConnConfig) error {
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}

func openOracle(dsn string) (*sql.DB, error) {
	if err := oracledsn.Validate(dsn); err != nil {
		return nil, err
	}
	return sql.Open(driverOracle, dsn)
}

func (c *Collector) openSQLServer() (*sql.DB, error) {
	connector, err := mssqldsn.OpenConnector(c.Driver, c.DSN, c.CloudAuth)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}
