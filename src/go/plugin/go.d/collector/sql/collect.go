// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

func (c *Collector) poll(ctx context.Context, check bool) error {
	if c.db == nil {
		if err := c.openConnection(ctx); err != nil {
			return err
		}
	}
	err := c.collectQueries(ctx, check)
	for _, q := range c.queries {
		for _, block := range q.blocks {
			if err != nil {
				block.abort()
				continue
			}
			block.newKeys = nil
			if !check {
				block.write()
			}
		}
	}
	return err
}

func (c *Collector) collectQueries(ctx context.Context, check bool) error {
	for i := range c.queries {
		q := &c.queries[i]
		duration, err := c.runSQL(ctx, q, check)
		if err != nil {
			return fmt.Errorf("%s: %w", q.description, err)
		}
		if !check {
			q.timing.Observe(float64(duration))
		}
	}
	return ctx.Err()
}

func (c *Collector) openConnection(ctx context.Context) error {
	if c.CloudAuth.IsEnabled() && c.Driver == "pgx" {
		return c.openPostgresAzureADConnection(ctx)
	}

	driverName, dsn, err := c.resolveConnectionParams()
	if err != nil {
		return err
	}

	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return fmt.Errorf("open %s: %w (dsn=%s)", driverName, err, redactDSN(dsn))
	}

	db.SetConnMaxLifetime(10 * time.Minute)

	pingCtx := ctx
	cancel := func() {}
	if d := c.Timeout.Duration(); d > 0 {
		pingCtx, cancel = context.WithTimeout(ctx, d)
	}
	defer cancel()

	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return fmt.Errorf("ping %s: %w (dsn=%s)", driverName, err, redactDSN(dsn))
	}

	c.db = db
	return nil
}

func (c *Collector) resolveConnectionParams() (string, string, error) {
	driverName := c.Driver
	dsn := c.DSN

	if c.CloudAuth.IsEnabled() {
		switch c.Driver {
		case "sqlserver", "azuresql":
			var err error
			dsn, err = sqladapter.BuildMSSQLAzureADDSN(c.DSN, c.CloudAuth)
			if err != nil {
				return "", "", fmt.Errorf("prepare cloud_auth SQL Server DSN: %w", err)
			}
			driverName = sqladapter.MSSQLAzureDriverName
		}
	}

	return driverName, dsn, nil
}

func (c *Collector) openPostgresAzureADConnection(ctx context.Context) error {
	if c.azureTokenProvider == nil {
		return errors.New("cloud auth token provider is not initialized for pgx")
	}

	cfg, err := pgx.ParseConfig(c.DSN)
	if err != nil {
		return fmt.Errorf("parse pgx DSN: %w", err)
	}

	db := stdlib.OpenDB(*cfg, stdlib.OptionBeforeConnect(c.azureADBeforeConnect))
	db.SetConnMaxLifetime(10 * time.Minute)

	pingCtx := ctx
	cancel := func() {}
	if d := c.Timeout.Duration(); d > 0 {
		pingCtx, cancel = context.WithTimeout(ctx, d)
	}
	defer cancel()

	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return fmt.Errorf("ping pgx: %w (dsn=%s)", err, redactDSN(c.DSN))
	}

	c.db = db
	return nil
}

func (c *Collector) azureADBeforeConnect(ctx context.Context, cfg *pgx.ConnConfig) error {
	token, _, err := c.azureTokenProvider.Token(ctx)
	if err != nil {
		return err
	}
	cfg.Password = token
	return nil
}

func redactDSN(dsn string) string {
	if dsn == "" {
		return dsn
	}

	// Find where authority starts (right after "://", if present)
	authStart := 0
	if i := strings.Index(dsn, "://"); i != -1 {
		authStart = i + 3
	}

	// Find the *last* '@' after authority start
	rel := strings.LastIndex(dsn[authStart:], "@")
	if rel == -1 {
		// no userinfo
		return dsn
	}
	at := authStart + rel

	// userinfo is between authority start and '@'
	userinfo := dsn[authStart:at]
	if userinfo == "" {
		// malformed/empty userinfo; leave unchanged
		return dsn
	}

	// If there's a colon, treat text before first ':' as user and the rest as password.
	if before, _, ok := strings.Cut(userinfo, ":"); ok {
		user := before
		// Keep user, redact password
		redacted := user + ":****"
		return dsn[:authStart] + redacted + dsn[at:]
	}

	// No password present -> redact entire username
	return dsn[:authStart] + "****" + dsn[at:]
}

func makeRawBytesSlice(size int) []any {
	values := make([]any, size)
	for i := range values {
		var b sql.RawBytes
		values[i] = &b
	}
	return values
}

func rawBytesToString(value any) string {
	if rb, ok := value.(*sql.RawBytes); ok && rb != nil {
		return string(*rb)
	}
	return ""
}

// local parser: int -> float -> bool -> 0
func toInt64(s string) int64 {
	if s == "" {
		return 0
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return int64(f)
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "true", "t", "yes", "y", "on", "up":
		return 1
	case "false", "f", "no", "n", "off", "down":
		return 0
	}
	return 0
}
