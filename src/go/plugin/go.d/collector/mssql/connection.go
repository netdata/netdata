// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"

	_ "github.com/microsoft/go-mssqldb"
	_ "github.com/microsoft/go-mssqldb/azuread"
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
		return nil, fmt.Errorf("error pinging database: %w", hidePassword(err))
	}
	return db, nil
}

// newConnectionPool configures a single-connection pool without dialing. Metrics ping it
// under the metrics timeout; Functions connect lazily under their own request contexts.
func (c *Collector) newConnectionPool() (*sql.DB, error) {
	driverName, dsn, err := c.driverAndDSN()
	if err != nil {
		return nil, err
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("error opening connection: %w", hidePassword(err))
	}

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	return db, nil
}

var (
	errMalformedDSN = errors.New("malformed DSN: separate the parameters with semicolons")

	rePasswordParam = regexp.MustCompile(`(?i)(password|pwd)\s*=`)
)

// hidePassword replaces an error that shows the password parameter. When the parameters are separated with spaces, the
// driver takes all of them for the server or the port and prints them.
func hidePassword(err error) error {
	if rePasswordParam.MatchString(err.Error()) {
		return errMalformedDSN
	}
	return err
}

// driverAndDSN returns the driver to open and the DSN it takes. Cloud authentication uses
// its own driver and adds its settings to the configured DSN.
func (c *Collector) driverAndDSN() (driverName, dsn string, err error) {
	driverName = sqladapter.MSSQLDriver(c.CloudAuth)
	if !c.CloudAuth.IsEnabled() {
		return driverName, c.DSN, nil
	}

	dsn, err = sqladapter.BuildMSSQLAzureADDSN(c.DSN, c.CloudAuth)
	if err != nil {
		return "", "", fmt.Errorf("error preparing cloud auth SQL Server DSN: %w", err)
	}
	return driverName, dsn, nil
}
