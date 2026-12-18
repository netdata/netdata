// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

const (
	queryVersion                    = "select version();"
	queryStatsMySQLGlobal           = "SELECT * FROM stats_mysql_global;"
	queryStatsMySQLMemoryMetrics    = "SELECT * FROM stats_memory_metrics;"
	queryStatsMySQLCommandsCounters = "SELECT * FROM stats_mysql_commands_counters;"
	queryStatsMySQLUsers            = "SELECT * FROM stats_mysql_users;"
	queryStatsMySQLConnectionPool   = "SELECT * FROM stats_mysql_connection_pool;"
)

// Check reads the same required tables as Collect without publishing observations.
func (c *Collector) collect(ctx context.Context, publish bool) error {
	if c.db == nil {
		if err := c.openConnection(ctx); err != nil {
			return err
		}
	}
	if !c.versionChecked {
		c.checkVersion(ctx)
		c.versionChecked = true
	}

	var seen bool
	groups := make(map[string]*statusCounts)
	for _, q := range []struct {
		query string
		write func(row)
	}{
		{queryStatsMySQLGlobal, c.metrics.writeVariable},
		{queryStatsMySQLMemoryMetrics, c.metrics.writeVariable},
		{queryStatsMySQLCommandsCounters, c.metrics.writeCommand},
		{queryStatsMySQLUsers, c.metrics.writeUser},
		{queryStatsMySQLConnectionPool, func(r row) { c.metrics.writeBackend(r, groups) }},
	} {
		err := c.forEachRow(ctx, q.query, func(r row) {
			seen = true
			if publish {
				q.write(r)
			}
		})
		if err != nil {
			return fmt.Errorf("query %s: %w", q.query, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !seen {
		return errors.New("no metrics collected")
	}
	if publish {
		c.metrics.writeHostgroups(groups)
	}
	return nil
}

type row map[string]string

// Each result set has fixed columns. Reuse the row and read fields by name regardless of column order.
func (c *Collector) forEachRow(ctx context.Context, query string, handle func(row)) error {
	c.Debugf("executing query: %s", query)
	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	r := make(row)
	_, err := sqlquery.QueryRows(ctx, c.db, query, func(column, value string, rowEnd bool) {
		r[column] = value
		if rowEnd {
			handle(r)
		}
	})
	return err
}
