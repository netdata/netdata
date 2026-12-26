// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"strings"
)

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

// collectDatabaseStatus reads the state of the databases, and keeps those with charts that are online in
// c.onlineDatabases for the backup metrics. It returns the names of the user databases visible in this poll, including
// offline ones.
func (c *Collector) collectDatabaseStatus(ctx context.Context) (map[string]bool, error) {
	m := &c.metrics.database
	clear(c.onlineDatabases)
	c.onlineDatabases = c.onlineDatabases[:0]
	userDatabases := make(map[string]bool)
	err := c.queryRows(ctx, queryDatabaseStatus, "database status", func(rows *sql.Rows) error {
		var id, state int64
		var database string
		var readOnly bool
		if err := rows.Scan(&id, &database, &state, &readOnly); err != nil {
			return err
		}
		if id > 4 {
			// Match RTRIM(instance_name) before trimming display labels. Leading spaces are significant.
			userDatabases[strings.TrimRight(database, " ")] = true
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
	return userDatabases, err
}
