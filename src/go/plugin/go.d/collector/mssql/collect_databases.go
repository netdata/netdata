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
	return c.writeRows(ctx, queryDatabaseSize, "database size", func(rows *sql.Rows) (func(), error) {
		var database string
		var size int64
		if err := rows.Scan(&database, &size); err != nil || !isWorkloadDatabase(database) {
			return nil, err
		}
		return func() {
			c.metrics.database.dataFileSize.Observe(float64(size), c.metrics.databaseLabels(database))
		}, nil
	})
}

// collectDatabaseStatus reads the state of the databases, and keeps the lists of databases that other parts need.
func (c *Collector) collectDatabaseStatus(ctx context.Context) error {
	m := &c.metrics.database
	var onlineDatabases []string
	userDatabases := make(map[string]bool)
	err := c.writeRows(ctx, queryDatabaseStatus, "database status", func(rows *sql.Rows) (func(), error) {
		var id, state int64
		var database string
		var readOnly bool
		if err := rows.Scan(&id, &database, &state, &readOnly); err != nil {
			return nil, err
		}
		if id > 4 {
			// Match RTRIM(instance_name) before trimming display labels. Leading spaces are significant.
			userDatabases[strings.TrimRight(database, " ")] = true
		}
		if !isWorkloadDatabase(database) {
			return nil, nil
		}

		accessMode := "read_write"
		if readOnly {
			accessMode = "read_only"
		}
		if state == 0 {
			onlineDatabases = append(onlineDatabases, database)
		}
		return func() {
			labels := c.metrics.databaseLabels(database)
			m.state.ObserveStateSet(databaseStates.point(state), labels)
			m.accessMode.ObserveStateSet(activeState(accessMode), labels)
		}, nil
	})
	if err != nil {
		return err
	}
	c.userDatabases, c.onlineDatabases = userDatabases, onlineDatabases
	return nil
}
