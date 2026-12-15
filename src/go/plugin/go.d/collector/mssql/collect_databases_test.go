// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_DatabaseLogCounters(t *testing.T) {
	rows := func() *sqlmock.Rows { return sqlmock.NewRows([]string{"database", "counter", "value"}) }

	tests := map[string]struct {
		rows *sqlmock.Rows
		want map[string]float64
	}{
		"all counters in any order": {
			rows: rows().
				AddRow("AppDB", "Log Shrinks", 2).
				AddRow("AppDB", "Log File(s) Used Size (KB)", 257).
				AddRow("AppDB", "Log Truncations", 3).
				AddRow("AppDB", "Log File(s) Size (KB)", 1024),
			want: map[string]float64{
				"database_log_size_used":    257 * 1024,
				"database_log_size_free":    767 * 1024,
				"database_log_percent_used": 2509,
				"database_log_shrinks":      2,
				"database_log_truncations":  3,
			},
		},
		"no used size": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Size (KB)", 1024).
				AddRow("AppDB", "Log Truncations", 3),
			want: map[string]float64{
				"database_log_truncations": 3,
			},
		},
		"used size above the file size": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Used Size (KB)", 150).
				AddRow("AppDB", "Log File(s) Size (KB)", 100),
			want: map[string]float64{
				"database_log_size_used":    150 * 1024,
				"database_log_size_free":    0,
				"database_log_percent_used": 15000,
			},
		},
		"zero file size": {
			rows: rows().
				AddRow("AppDB", "Log File(s) Size (KB)", 0).
				AddRow("AppDB", "Log File(s) Used Size (KB)", 3),
			want: map[string]float64{},
		},
		"negative counter": {
			rows: rows().AddRow("AppDB", "Log Shrinks", -1),
			want: map[string]float64{},
		},
		"row that cannot be read": {
			rows: rows().
				AddRow("AppDB", "Log Shrinks", nil).
				AddRow("AppDB", "Log Truncations", 3),
			want: map[string]float64{
				"database_log_truncations": 3,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryDatabaseLogCounters).WillReturnRows(test.rows)

			require.NoError(t, runCycle(t, c, t.Context(), c.collectDatabaseLogCounters))

			got := make(map[string]float64)
			c.MetricStore().Read().ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
				assert.Equal(t, map[string]string{"database": "AppDB"}, labels.CloneMap())
				got[metric] = value
			})
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_DatabaseLogCountersFailure(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryDatabaseLogCounters).WillReturnError(errors.New("access denied"))

	assert.ErrorContains(t, runCycle(t, c, t.Context(), c.collectDatabaseLogCounters), "access denied")
}
