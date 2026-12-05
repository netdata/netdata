// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

func (c *Collector) doQueryRow(query string, dest ...any) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()

	return c.db.QueryRowContext(ctx, query).Scan(dest...)
}

func (c *Collector) doQuery(query string, assign func(column, value string, rowEnd bool)) error {
	return c.doDBQuery(c.db, query, assign)
}

func (c *Collector) doDBQuery(db *sql.DB, query string, assign func(column, value string, rowEnd bool), args ...any) error {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()

	_, err := sqlquery.QueryRows(ctx, db, query, assign, args...)
	return err
}

func parseInt(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

func parseFloat(s string) int64 {
	v, _ := strconv.ParseFloat(s, 64)
	return int64(v)
}

func removeSpaces(s string) string {
	return reSpace.ReplaceAllString(s, "_")
}

var reSpace = regexp.MustCompile(`\s+`)
