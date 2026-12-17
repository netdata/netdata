// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
)

// Older versions answer SHOW VERSION with a notice instead of a row.
var minSupportedVersion = semver.Version{
	Major: 1,
	Minor: 12,
}

var reVersion = regexp.MustCompile(`\d+\.\d+\.\d+`)

// ensureConnection opens the connection pool and checks the server version once.
func (c *Collector) ensureConnection(ctx context.Context) error {
	if c.db == nil {
		db, err := c.openConnection()
		if err != nil {
			return err
		}
		c.db = db
	}

	if c.versionChecked {
		return nil
	}
	if err := c.checkVersion(ctx); err != nil {
		return fmt.Errorf("SHOW VERSION: %w", err)
	}
	c.versionChecked = true

	return nil
}

// openConnection configures a single-connection pool without dialing.
func (c *Collector) openConnection() (*sql.DB, error) {
	cfg, err := pgdsn.ParseConfig(c.DSN)
	if err != nil {
		return nil, err
	}
	// The admin console knows only its own commands, so prepared statements and driver pings fail.
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	neverPing := stdlib.OptionShouldPing(func(context.Context, stdlib.ShouldPingParams) bool { return false })

	db := sql.OpenDB(pgdsn.SafeConnector(stdlib.GetConnector(*cfg, neverPing)))
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	return db, nil
}

func (c *Collector) checkVersion(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()

	var response string
	if err := c.db.QueryRowContext(ctx, queryShowVersion).Scan(&response); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no version returned, PgBouncer %s or later is required", minSupportedVersion)
		}
		return err
	}
	c.Debugf("connected to %s", response)

	if !strings.Contains(response, "PgBouncer") {
		return fmt.Errorf("the server is not PgBouncer: %q", response)
	}
	version, err := semver.New(reVersion.FindString(response))
	if err != nil {
		return fmt.Errorf("no version number in %q", response)
	}
	if version.LT(minSupportedVersion) {
		return fmt.Errorf("PgBouncer %s is not supported, %s or later is required", version, minSupportedVersion)
	}
	return nil
}
