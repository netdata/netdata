// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/yugabytedb/yugabytedbfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlpool"
)

// funcDeps gives the Functions the job's SQL connection without exposing the collector to them.
type funcDeps struct {
	collector *Collector
}

func (d funcDeps) OpenDB(ctx context.Context) (*sql.DB, error) {
	return d.collector.openDB(ctx)
}

// openDB connects to the YSQL API. Only the Functions need it: charts come from the HTTP endpoint.
func (c *Collector) openDB(ctx context.Context) (*sql.DB, error) {
	if c.Functions.DSN == "" {
		return nil, yugabytedbfunc.ErrDSNNotSet
	}

	connector, err := pgdsn.OpenConnector(c.Functions.DSN)
	if err != nil {
		return nil, fmt.Errorf("error opening SQL connection: %w", err)
	}

	timeout := c.Timeout.Duration()
	if timeout <= 0 {
		timeout = time.Second
	}

	db := sqlpool.OpenSingle(connector, timeout)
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
