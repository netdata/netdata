// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

// ensureConnection connects on first use. The pool then serves the job and its Functions
// until Cleanup.
func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db != nil {
		return nil
	}

	db, err := c.openDB()
	if err != nil {
		return fmt.Errorf("open %s connection: %w", c.Driver, hideDSN(err))
	}
	db.SetConnMaxLifetime(10 * time.Minute)

	ctx, cancel := withTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return fmt.Errorf("connect to %s: %w", c.Driver, hideDSN(err))
	}
	c.db = db
	return nil
}

// openDB prepares the pool without connecting.
func (c *Collector) openDB() (*sql.DB, error) {
	if !c.CloudAuth.IsEnabled() {
		return sql.Open(c.Driver, c.DSN)
	}
	if c.Driver == driverPostgres {
		return c.openAzurePostgres()
	}

	dsn, err := sqladapter.BuildMSSQLAzureADDSN(c.DSN, c.CloudAuth)
	if err != nil {
		return nil, fmt.Errorf("add cloud_auth to the DSN: %w", err)
	}
	return sql.Open(sqladapter.MSSQLDriver(c.CloudAuth), dsn)
}

func (c *Collector) openAzurePostgres() (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return nil, err
	}
	return stdlib.OpenDB(*cfg, stdlib.OptionBeforeConnect(c.setAzureToken)), nil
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

var errInvalidDSNURL = errors.New(
	"the DSN is not a valid URL (special characters in the user name and password must be percent-encoded)",
)

// hideDSN keeps credentials out of errors. Drivers do not print the DSN, except when they
// return the error of url.Parse, which quotes the whole URL.
func hideDSN(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Op == "parse" {
		return errInvalidDSNURL
	}
	return err
}
