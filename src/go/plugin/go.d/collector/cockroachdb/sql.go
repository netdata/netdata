// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/cockroachdb/crdbfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
)

type functionDeps struct{ c *Collector }

func (d functionDeps) OpenDB(ctx context.Context) (*sql.DB, error) {
	if d.c.Functions.DSN == "" {
		return nil, crdbfunc.ErrDSNNotSet
	}

	connector, err := pgdsn.OpenConnector(d.c.Functions.DSN)
	if err != nil {
		return nil, fmt.Errorf("error opening SQL connection: %w", err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	timeout := d.c.Timeout.Duration()
	if timeout <= 0 {
		timeout = time.Second
	}
	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("error pinging SQL connection: %w", err)
	}

	setCtx, cancel := context.WithTimeout(ctx, timeout)
	if _, err := db.ExecContext(setCtx, "SET allow_unsafe_internals = on"); err != nil {
		d.c.Debugf("unable to set allow_unsafe_internals: %v", err)
	}
	cancel()

	return db, nil
}
