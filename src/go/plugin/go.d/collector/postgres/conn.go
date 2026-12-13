// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func (c *Collector) openPrimaryConnection() (*sql.DB, error) {
	db, err := c.newConnectionPool()
	if err != nil {
		return nil, err
	}
	if err := c.ping(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error on pinging the Postgres database: %v", err)
	}
	return db, nil
}

// newConnectionPool configures a single-connection pool for the DSN database without dialing.
// Metrics ping it under the metrics timeout; Functions connect under their request contexts.
func (c *Collector) newConnectionPool() (*sql.DB, error) {
	if c.CloudAuth.IsEnabled() {
		cfg, err := pgx.ParseConfig(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("error on parsing DSN: %v", err)
		}
		connector, err := c.azureADConnector(cfg, "Postgres database")
		if err != nil {
			return nil, err
		}
		return c.newDSNPool(connector), nil
	}

	connector, err := dsnConnector(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("error on opening a connection with the Postgres database: %v", err)
	}
	return c.newDSNPool(connector), nil
}

// newDSNPool opens a pool for the DSN database, which both metrics and Functions connect to. It reports the
// connections the server refuses because of a connection limit (shareMetricsConnAfterRefusal): a Function session
// can be what took the slot.
func (c *Collector) newDSNPool(connector driver.Connector) *sql.DB {
	return newPool(refusalObserver{Connector: connector, refused: c.shareMetricsConnAfterRefusal})
}

func (c *Collector) openSecondaryConnection(dbname string) (*sql.DB, error) {
	// Secondary metrics reuse the job's credentials. Let pgx match the job database in the passfile first.
	cfg, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return nil, errTargetConfig
	}
	cfg.Database = dbname

	target := fmt.Sprintf("secondary Postgres database [%s]", dbname)
	var connector driver.Connector
	if c.CloudAuth.IsEnabled() {
		connector, err = c.azureADConnector(cfg, target)
		if err != nil {
			return nil, err
		}
	} else {
		connector = stdlib.GetConnector(*cfg)
	}
	db := newPool(connector)
	if err := c.ping(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error on pinging the %s: %w", target, err)
	}
	return db, nil
}

// dsnConnector returns a connector for a DSN or a registered connection config, without dialing.
func dsnConnector(dsn string) (driver.Connector, error) {
	return stdlib.GetDefaultDriver().(driver.DriverContext).OpenConnector(dsn)
}

// azureADConnector returns a connector that authenticates with an Azure AD token, without dialing.
func (c *Collector) azureADConnector(cfg *pgx.ConnConfig, target string) (driver.Connector, error) {
	if c.azureTokenProvider == nil {
		return nil, fmt.Errorf("cloud auth token provider is not initialized for %s", target)
	}
	return stdlib.GetConnector(*cfg, stdlib.OptionBeforeConnect(c.azureADBeforeConnect)), nil
}

func (c *Collector) ping(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()
	return db.PingContext(ctx)
}

// connMaxLifetime is the age at which a pool closes a connection and opens a new one on next use.
const connMaxLifetime = 10 * time.Minute

// newPool opens a single-connection pool over connector, without dialing. Its sessions mark every statement they
// send (markedConn).
func newPool(connector driver.Connector) *sql.DB {
	db := sql.OpenDB(markingConnector{connector})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(connMaxLifetime)
	return db
}

func (c *Collector) azureADBeforeConnect(ctx context.Context, cfg *pgx.ConnConfig) error {
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}
