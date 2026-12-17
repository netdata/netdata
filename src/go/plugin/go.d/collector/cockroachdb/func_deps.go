// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cockroachdb/crdbfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
)

// funcDeps gives the Functions the job's SQL connection without exposing the collector to them.
type funcDeps struct {
	collector *Collector
}

func (d funcDeps) OpenDB(ctx context.Context) (*sql.DB, error) {
	return d.collector.openDB(ctx)
}

// openDB connects to the node over SQL. Only the Functions need it: charts come from the HTTP endpoint.
func (c *Collector) openDB(ctx context.Context) (*sql.DB, error) {
	if c.Functions.DSN == "" {
		return nil, crdbfunc.ErrDSNNotSet
	}

	connector, err := pgdsn.OpenConnector(c.Functions.DSN)
	if err != nil {
		return nil, fmt.Errorf("error opening SQL connection: %w", err)
	}

	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	timeout := c.Timeout.Duration()
	if timeout <= 0 {
		timeout = time.Second
	}

	if err := pingDB(ctx, db, timeout); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error pinging SQL connection: %w", err)
	}
	if err := allowUnsafeInternals(ctx, db, timeout); err != nil {
		c.Debugf("unable to set allow_unsafe_internals: %v", err)
	}

	return db, nil
}

func pingDB(ctx context.Context, db *sql.DB, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return db.PingContext(ctx)
}

// allowUnsafeInternals lets the session read crdb_internal, which CockroachDB 26.1 and later refuse by default.
// Versions without the setting return an error and need no permission.
func allowUnsafeInternals(ctx context.Context, db *sql.DB, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := db.ExecContext(ctx, "SET allow_unsafe_internals = on")
	return err
}
