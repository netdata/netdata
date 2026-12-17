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

// connMaxLifetime is the age at which a pool closes a connection and opens a new one on next use.
const connMaxLifetime = 10 * time.Minute

// newPool opens a single-connection pool over connector, without dialing. Its sessions mark every statement they
// send (markedConn). timeout limits the connection attempts that have no deadline (limitedConnector).
func newPool(connector driver.Connector, timeout time.Duration) *sql.DB {
	db := sql.OpenDB(limitedConnector{Connector: markingConnector{connector}, timeout: timeout})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(connMaxLifetime)
	return db
}

// limitedConnector limits the whole connection attempt when it has no deadline: the token request, the dial and the
// handshake. database/sql connects with a context of its own when a connection ends while a request waits for it. If
// the server accepts that attempt and does not answer, it would keep the only connection of the pool. An attempt with
// the deadline of a request keeps it: a Function timeout can be longer than the job timeout.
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

func (c *Collector) azureADBeforeConnect(ctx context.Context, cfg *pgx.ConnConfig) error {
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}
