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

// row is one result row by column name.
type row map[string]string

// collect reads every statistics table and, when write is set, writes the rows to the metric store. An error on any
// table fails the whole collection.
func (c *Collector) collect(ctx context.Context, write bool) error {
	if err := c.ensureConnection(ctx); err != nil {
		return err
	}

	hostgroups := make(map[string]*backendStatusCounts)
	var rows int
	for _, table := range []struct {
		name  string
		query string
		write func(row)
	}{
		{"stats_mysql_global", queryStatsMySQLGlobal, c.metrics.writeVariable},
		{"stats_memory_metrics", queryStatsMySQLMemoryMetrics, c.metrics.writeVariable},
		{"stats_mysql_commands_counters", queryStatsMySQLCommandsCounters, c.metrics.writeCommand},
		{"stats_mysql_users", queryStatsMySQLUsers, c.metrics.writeUser},
		{"stats_mysql_connection_pool", queryStatsMySQLConnectionPool, func(r row) { c.metrics.writeBackend(r, hostgroups) }},
	} {
		err := c.forEachRow(ctx, table.query, func(r row) {
			rows++
			if write {
				table.write(r)
			}
		})
		if err != nil {
			return fmt.Errorf("query %s: %w", table.name, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if rows == 0 {
		return errors.New("no metrics collected")
	}
	if write {
		c.metrics.writeHostgroups(hostgroups)
	}
	return nil
}

// forEachRow runs query and calls handle for every row. handle gets the same map for every row: each result set has
// fixed columns, so a row overwrites every value of the previous one.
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
