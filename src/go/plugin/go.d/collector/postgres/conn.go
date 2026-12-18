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

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlpool"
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
		cfg, err := pgdsn.ParseConfig(c.DSN)
		if err != nil {
			return nil, fmt.Errorf("error on parsing DSN: %v", err)
		}
		connector, err := c.azureADConnector(cfg, "Postgres database")
		if err != nil {
			return nil, err
		}
		return c.newDSNPool(pgdsn.SafeConnector(connector)), nil
	}

	connector, err := pgdsn.OpenConnector(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("error on opening a connection with the Postgres database: %v", err)
	}
	return c.newDSNPool(connector), nil
}

// newDSNPool opens a pool for the DSN database, which both metrics and Functions connect to. It reports the
// connections the server refuses because of a connection limit (shareMetricsConnAfterRefusal): a Function session
// can be what took the slot.
func (c *Collector) newDSNPool(connector driver.Connector) *sql.DB {
	return newPool(refusalObserver{Connector: connector, refused: c.shareMetricsConnAfterRefusal}, c.Timeout.Duration())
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
	db := newPool(connector, c.Timeout.Duration())
	if err := c.ping(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error on pinging the %s: %w", target, err)
	}
	return db, nil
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

// newPool opens a single-connection pool over connector, without dialing. Its sessions mark every statement they
// send (markedConn). timeout limits the connection attempts that have no deadline, including their Azure AD token
// request.
func newPool(connector driver.Connector, timeout time.Duration) *sql.DB {
	return sqlpool.OpenSingle(markingConnector{connector}, timeout)
}

func (c *Collector) azureADBeforeConnect(ctx context.Context, cfg *pgx.ConnConfig) error {
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}
