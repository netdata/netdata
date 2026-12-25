// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_CounterDatabases(t *testing.T) {
	c, m := mockCollector(t)
	rows := requiredCounterRows()
	for _, database := range []string{
		"master", "AppDB", "Offline",
		"model_AppDB",  // a user database with the prefix of internal ones
		"model_msdb",   // SQL Server does not list its internal databases
		"BeingCreated", // not listed before CREATE DATABASE ends
	} {
		for _, counter := range []string{
			"Active Transactions", "Transactions/sec", "Write Transactions/sec", "Backup/Restore Throughput/sec",
			"Log Bytes Flushed/sec", "Log Flushes/sec", "Log Growths",
			"Log Truncations", "Log Shrinks", "Log File(s) Size (KB)", "Log File(s) Used Size (KB)",
		} {
			rows.AddRow("SQLServer:Databases", counter, database, 1)
		}
	}
	m.ExpectQuery(queryPerformanceCounters).WillReturnRows(rows)
	m.ExpectQuery(queryDatabaseStatus).WillReturnRows(databaseStatusRows().
		AddRow(1, "master", 0, false).
		AddRow(5, "AppDB", 0, false).
		AddRow(6, "Offline", 6, false).
		AddRow(7, "model_AppDB", 0, false))

	require.NoError(t, runCycle(t, c, t.Context(), databaseCounters(c)))

	all := []string{"AppDB", "BeingCreated", "Offline", "master"}
	user := []string{"AppDB", "Offline", "model_AppDB"}
	assert.Equal(t, map[string][]string{
		"database_active_transactions":       all,
		"database_transactions":              all,
		"database_write_transactions":        all,
		"database_backup_restore_throughput": all,
		"database_log_flushed":               all,
		"database_log_flushes":               all,
		"database_log_growths":               all,
		"database_log_truncations":           user,
		"database_log_shrinks":               user,
		"database_log_size_used":             user,
		"database_log_size_free":             user,
		"database_log_percent_used":          user,
	}, databasesByMetric(c))
}

// Database charts keep trimmed labels. Log counters must first match the actual catalog name.
func TestCollector_DatabaseCounterIdentity(t *testing.T) {
	for name, test := range map[string]struct {
		other string
		user  string
	}{
		"system database":   {"master", " master"},
		"internal database": {"model_msdb", " model_msdb"},
		"hidden database":   {"AppDB", " AppDB"},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			// Interleave the rows so a match on the label would combine two different files.
			rows := requiredCounterRows().
				AddRow("SQLServer:Databases", "Log File(s) Size (KB)", test.user, 16376).
				AddRow("SQLServer:Databases", "Log File(s) Size (KB)", test.other, 2040).
				AddRow("SQLServer:Databases", "Log File(s) Used Size (KB)", test.other, 20).
				AddRow("SQLServer:Databases", "Log File(s) Used Size (KB)", test.user, 100).
				AddRow("SQLServer:Databases", "Log Truncations", test.user, 5).
				AddRow("SQLServer:Databases", "Log Truncations", test.other, 7).
				AddRow("SQLServer:Databases", "Log Shrinks", test.other, 3)
			m.ExpectQuery(queryPerformanceCounters).WillReturnRows(rows)
			m.ExpectQuery(queryDatabaseStatus).WillReturnRows(databaseStatusRows().
				AddRow(1, "master", 0, false).AddRow(5, test.user, 0, false))

			require.NoError(t, runCycle(t, c, t.Context(), databaseCounters(c)))
			assert.Equal(t, map[string]float64{
				"database_log_size_used":    100 * 1024,
				"database_log_size_free":    (16376 - 100) * 1024,
				"database_log_percent_used": 61,
				"database_log_truncations":  5,
			}, databaseMetricValues(t, c, test.other))
		})
	}
}

func databaseMetricValues(t *testing.T, c *Collector, wantDatabase string) map[string]float64 {
	t.Helper()
	got := make(map[string]float64)
	c.MetricStore().Read().ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
		if database, ok := labels.Get("database"); ok {
			assert.Equal(t, wantDatabase, database)
			got[metric] = value
		}
	})
	return got
}

// databaseCounters runs the part of a cycle that the counters of databases depend on.
func databaseCounters(c *Collector) func(context.Context) error {
	return func(ctx context.Context) error {
		counters, err := c.readPerformanceCounters(ctx)
		if err != nil {
			return err
		}
		userDatabases, err := c.collectDatabaseStatus(ctx)
		if err != nil {
			return err
		}
		c.writePerformanceCounters(counters, userDatabases)
		return nil
	}
}

func databasesByMetric(c *Collector) map[string][]string {
	databases := make(map[string][]string)
	c.MetricStore().Read().ForEachSeries(func(metric string, labels metrix.LabelView, _ float64) {
		if database, ok := labels.Get("database"); ok {
			databases[metric] = append(databases[metric], database)
		}
	})
	for _, names := range databases {
		slices.Sort(names)
	}
	return databases
}

func TestCollector_DatabaseLogCounters(t *testing.T) {
	type counters []struct {
		name  string
		value any
	}

	tests := map[string]struct {
		counters counters
		want     map[string]float64
	}{
		"all counters in any order": {
			counters: counters{
				{"Log Shrinks", 2},
				{"Log File(s) Used Size (KB)", 257},
				{"Log Truncations", 3},
				{"Log File(s) Size (KB)", 1024},
			},
			want: map[string]float64{
				"database_log_size_used":    257 * 1024,
				"database_log_size_free":    767 * 1024,
				"database_log_percent_used": 2509,
				"database_log_shrinks":      2,
				"database_log_truncations":  3,
			},
		},
		"no used size": {
			counters: counters{
				{"Log File(s) Size (KB)", 1024},
				{"Log Truncations", 3},
			},
			want: map[string]float64{
				"database_log_truncations": 3,
			},
		},
		"used size above the file size": {
			counters: counters{
				{"Log File(s) Used Size (KB)", 150},
				{"Log File(s) Size (KB)", 100},
			},
			want: map[string]float64{
				"database_log_size_used":    150 * 1024,
				"database_log_size_free":    0,
				"database_log_percent_used": 15000,
			},
		},
		"zero file size": {
			counters: counters{
				{"Log File(s) Size (KB)", 0},
				{"Log File(s) Used Size (KB)", 3},
			},
			want: map[string]float64{},
		},
		"negative counter": {
			counters: counters{{"Log Shrinks", -1}},
			want:     map[string]float64{},
		},
		"row that cannot be read": {
			counters: counters{
				{"Log Shrinks", nil},
				{"Log Truncations", 3},
			},
			want: map[string]float64{
				"database_log_truncations": 3,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			rows := requiredCounterRows()
			for _, counter := range test.counters {
				rows.AddRow("SQLServer:Databases", counter.name, "AppDB", counter.value)
			}
			m.ExpectQuery(queryPerformanceCounters).WillReturnRows(rows)
			m.ExpectQuery(queryDatabaseStatus).WillReturnRows(databaseStatusRows().AddRow(5, "AppDB", 0, false))

			require.NoError(t, runCycle(t, c, t.Context(), databaseCounters(c)))

			assert.Equal(t, test.want, databaseMetricValues(t, c, "AppDB"))
		})
	}
}
