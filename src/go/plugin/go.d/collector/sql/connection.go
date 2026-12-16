// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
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
	switch {
	case c.Driver == driverPostgres && c.CloudAuth.IsEnabled():
		return c.openAzurePostgres()
	case c.Driver == driverPostgres:
		return openPostgres(c.DSN)
	case c.CloudAuth.IsEnabled():
		return c.openAzureSQLServer()
	case c.Driver == driverMySQL && !isMySQLDSN(c.DSN):
		return nil, errInvalidDSN
	default:
		return sql.Open(c.Driver, c.DSN)
	}
}

func (c *Collector) openAzureSQLServer() (*sql.DB, error) {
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

func openPostgres(dsn string) (*sql.DB, error) {
	connector, err := stdlib.GetDefaultDriver().(driver.DriverContext).OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(postgresConnector{
		Connector: connector,
	}), nil
}

// postgresConnector hides the DSN in the errors of every connection. pgx parses the DSN and
// reads its certificate files each time, so a query or a Function can get such an error too.
type postgresConnector struct{ driver.Connector }

func (c postgresConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, hideDSN(err)
	}
	return conn, nil
}

// isMySQLDSN also rejects an unknown network. The driver takes everything before the address
// as the network when the DSN has no "@", and prints it together with the password.
func isMySQLDSN(dsn string) bool {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return false
	}
	switch cfg.Net {
	case "tcp", "tcp4", "tcp6", "unix":
		return true
	}
	return false
}

var errInvalidDSN = errors.New(
	"the DSN is not valid (check its format; in a URL, percent-encode special characters in the user name and password)",
)

// hideDSN keeps credentials out of errors: a driver that cannot parse the DSN quotes it, and
// pgx masks only the passwords that it recognizes.
func hideDSN(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok && urlErr.Op == "parse" {
		return errInvalidDSN
	}
	if _, ok := errors.AsType[*pgconn.ParseConfigError](err); ok {
		if fileErr, ok := errors.AsType[*fs.PathError](err); ok {
			return fileErr // a certificate or service file that the DSN refers to
		}
		return errInvalidDSN
	}
	return err
}
