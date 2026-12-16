// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

// SHOW STATS changed in PgBouncer 1.8.0.
var minSupportedVersion = semver.Version{Major: 1, Minor: 8, Patch: 0}

const (
	queryShowVersion   = "SHOW VERSION;"
	queryShowConfig    = "SHOW CONFIG;"
	queryShowDatabases = "SHOW DATABASES;"
	queryShowStats     = "SHOW STATS;"
	queryShowPools     = "SHOW POOLS;"
)

func (c *Collector) collect(ctx context.Context) (*snapshot, error) {
	if c.db == nil {
		if err := c.openConnection(); err != nil {
			return nil, err
		}
	}
	if !c.versionChecked {
		ver, err := c.queryVersion(ctx)
		if err != nil {
			return nil, fmt.Errorf("SHOW VERSION: %w", err)
		}
		c.Debugf("connected to PgBouncer v%s", ver)
		if ver.LE(minSupportedVersion) {
			return nil, fmt.Errorf("unsupported PgBouncer version v%s, required newer than v%s", ver, minSupportedVersion)
		}
		c.versionChecked = true
	}

	limit, err := c.queryMaxClientConn(ctx)
	if err != nil {
		return nil, err
	}
	s := &snapshot{
		maxClientConn: limit,
		dbs:           make(map[string]*dbMetrics),
		postgresNames: make(map[string]string),
	}
	if err := c.collectDatabases(ctx, s); err != nil {
		return nil, err
	}
	if err := c.collectStats(ctx, s); err != nil {
		return nil, err
	}
	if err := c.collectPools(ctx, s); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// SHOW STATS or SHOW POOLS can still name an alias missing from SHOW DATABASES.
	// Carry its backend label only while at least one query reports the alias.
	for name := range s.dbs {
		if _, ok := s.postgresNames[name]; !ok {
			s.postgresNames[name] = c.postgresNames[name]
		}
	}
	c.postgresNames = s.postgresNames
	return s, nil
}

var reVersion = regexp.MustCompile(`\d+\.\d+\.\d+`)

func (c *Collector) queryVersion(ctx context.Context) (*semver.Version, error) {
	q := queryShowVersion
	c.Debugf("executing query: %v", q)

	var resp string
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	if err := c.db.QueryRowContext(ctx, q).Scan(&resp); err != nil {
		return nil, err
	}

	if !strings.Contains(resp, "PgBouncer") {
		return nil, errors.New("expected a PgBouncer instance")
	}

	ver := reVersion.FindString(resp)
	if ver == "" {
		return nil, errors.New("could not parse PgBouncer version")
	}

	v, err := semver.New(ver)
	if err != nil {
		return nil, fmt.Errorf("couldn't parse version string '%s': %v", ver, err)
	}

	return v, nil
}

func (c *Collector) openConnection() error {
	cfg, err := pgdsn.ParseConfig(c.DSN)
	if err != nil {
		return err
	}

	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol

	connector := stdlib.GetConnector(*cfg, stdlib.OptionShouldPing(func(context.Context, stdlib.ShouldPingParams) bool {
		return false
	}))
	db := sql.OpenDB(pgdsn.SafeConnector(connector))

	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(10 * time.Minute)

	c.db = db

	return nil
}

func (c *Collector) collectQuery(ctx context.Context, query string, assign func(column, value string)) error {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	c.Debugf("executing query: %v", query)
	_, err := sqlquery.QueryRows(ctx, c.db, query, func(column, value string, _ bool) {
		assign(column, value)
	})
	if err != nil {
		return fmt.Errorf("%s: %w", strings.TrimSuffix(query, ";"), err)
	}
	return nil
}

func parseInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}
