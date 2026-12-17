// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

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

	timeout := c.Timeout.Duration()
	if timeout <= 0 {
		timeout = time.Second
	}

	db := sql.OpenDB(internalsConnector{Connector: connector, timeout: timeout})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	if err := pingDB(ctx, db, timeout); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error pinging SQL connection: %w", err)
	}

	return db, nil
}

func pingDB(ctx context.Context, db *sql.DB, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return db.PingContext(ctx)
}

// internalsConnector lets every session of the pool read crdb_internal, which CockroachDB 26.1 and later refuse by
// default. The setting belongs to a session, and the pool replaces its connections.
type internalsConnector struct {
	driver.Connector
	// timeout limits the whole Connect: the pool can call it with a context that has no deadline.
	timeout time.Duration
}

func (c internalsConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := allowUnsafeInternals(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func allowUnsafeInternals(ctx context.Context, conn driver.Conn) error {
	execer, ok := conn.(driver.ExecerContext)
	if !ok {
		return errors.New("the SQL driver cannot run a statement without preparing it")
	}
	_, err := execer.ExecContext(ctx, "SET allow_unsafe_internals = on", nil)
	// Versions without the setting reject the statement. They allow the access, and the session stays usable.
	if _, rejected := errors.AsType[*pgconn.PgError](err); rejected {
		return nil
	}
	return err
}
