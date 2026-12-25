// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"strings"
)

func (c *Collector) collectDatabases(ctx context.Context) error {
	return runInOrder(ctx,
		c.collectDatabaseSize,
		c.collectDatabaseStatus,
	)
}

// isWorkloadDatabase reports whether a database gets charts. SQL Server keeps internal
// databases under the model_ prefix.
func isWorkloadDatabase(name string) bool {
	name = strings.TrimSpace(name)
	return name != "" && !strings.HasPrefix(name, "model_")
}

func (c *Collector) collectDatabaseSize(ctx context.Context) error {
	return c.queryRows(ctx, queryDatabaseSize, "database size", func(rows *sql.Rows) error {
		var database string
		var size int64
		if err := rows.Scan(&database, &size); err != nil {
			return err
		}
		if isWorkloadDatabase(database) {
			c.metrics.database.dataFileSize.Observe(float64(size), c.metrics.databaseLabels(database))
		}
		return nil
	})
}

func (c *Collector) collectDatabaseStatus(ctx context.Context) error {
	m := &c.metrics.database
	clear(c.onlineDatabases)
	c.onlineDatabases = c.onlineDatabases[:0]
	c.userDatabases = make(map[string]bool)
	return c.queryRows(ctx, queryDatabaseStatus, "database status", func(rows *sql.Rows) error {
		var id, state int64
		var database string
		var readOnly bool
		if err := rows.Scan(&id, &database, &state, &readOnly); err != nil {
			return err
		}
		if id > 4 {
			c.userDatabases[strings.TrimSpace(database)] = true
		}
		if !isWorkloadDatabase(database) {
			return nil
		}

		accessMode := "read_write"
		if readOnly {
			accessMode = "read_only"
		}
		if state == 0 {
			c.onlineDatabases = append(c.onlineDatabases, database)
		}
		labels := c.metrics.databaseLabels(database)
		m.state.ObserveStateSet(databaseStates.point(state), labels)
		m.accessMode.ObserveStateSet(activeState(accessMode), labels)
		return nil
	})
}
