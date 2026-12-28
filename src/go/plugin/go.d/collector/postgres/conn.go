// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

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
		if _, err := pgdsn.ParseConfig(c.DSN); err != nil {
			return nil, fmt.Errorf("error on parsing DSN: %v", err)
		}
	}
	// Every connection parses the DSN again, so it uses the current password file.
	connector := c.sessionConnector(func() (*pgx.ConnConfig, error) { return pgx.ParseConfig(c.DSN) })
	return c.newDSNPool(pgdsn.SafeConnector(connector)), nil
}

// newDSNPool opens a pool for the DSN database, which both metrics and Functions connect to. It reports the
// connections the server refuses because of a connection limit (shareMetricsConnAfterRefusal): a Function session
// can be what took the slot.
func (c *Collector) newDSNPool(connector driver.Connector) *sql.DB {
	observer := refusalObserver{Connector: connector, refused: c.shareMetricsConnAfterRefusal}
	return sqlpool.OpenSingle(observer, c.Timeout.Duration())
}

func (c *Collector) openSecondaryConnection(dbname string) (*sql.DB, error) {
	// Secondary metrics reuse the job's credentials. Let pgx match the job database in the passfile first.
	cfg, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return nil, errTargetConfig
	}
	cfg.Database = dbname

	connector := c.sessionConnector(func() (*pgx.ConnConfig, error) { return cfg, nil })
	db := sqlpool.OpenSingle(connector, c.Timeout.Duration())
	if err := c.ping(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error on pinging the secondary Postgres database [%s]: %w", dbname, err)
	}
	return db, nil
}

// sessionConnector returns the connector that opens the sessions of every pool, with the job's authentication. config
// returns the settings of a new connection.
func (c *Collector) sessionConnector(config func() (*pgx.ConnConfig, error)) catalogConnector {
	var options []stdlib.OptionOpenDB
	if c.CloudAuth.IsEnabled() {
		options = append(options, stdlib.OptionBeforeConnect(c.azureADBeforeConnect))
	}
	return catalogConnector{config: config, options: options}
}

func (c *Collector) ping(db *sql.DB) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()
	return db.PingContext(ctx)
}

func (c *Collector) azureADBeforeConnect(ctx context.Context, cfg *pgx.ConnConfig) error {
	if c.azureTokenProvider == nil {
		return errors.New("cloud auth token provider is not initialized")
	}
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}
