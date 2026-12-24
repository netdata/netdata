// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_DatabaseIOLatency(t *testing.T) {
	const appDB, tempdb = "AppDB", "tempdb"
	latency := func(c *Collector, database, kind string) (float64, bool) {
		return c.MetricStore().Read().Value("database_io_latency_"+kind, metrix.Labels{
			"database": database,
		})
	}
	first := func() *sqlmock.Rows {
		return databaseIORows().
			AddRow(5, appDB, 100, 1000, 200, 400, 0, 0, 50, 100).
			AddRow(tempdbID, tempdb, 10, 20, 30, 40, 0, 0, 0, 0)
	}

	tests := map[string]struct {
		restarted    bool
		second       *sqlmock.Rows
		wantDataRead map[string]float64 // by database
	}{
		"average of the operations since the last read": {
			second: databaseIORows().
				AddRow(5, appDB, 104, 1050, 200, 400, 0, 0, 50, 100).
				AddRow(tempdbID, tempdb, 12, 25, 30, 40, 0, 0, 0, 0),
			wantDataRead: map[string]float64{
				appDB:  12.5,
				tempdb: 2.5,
			},
		},
		"fast operations": {
			second: databaseIORows().AddRow(5, appDB, 110, 1000, 200, 400, 0, 0, 50, 100),
			wantDataRead: map[string]float64{
				appDB: 0,
			},
		},
		"no reads": {
			second: databaseIORows().AddRow(5, appDB, 100, 1000, 300, 500, 0, 0, 50, 100),
		},
		"database closed and opened again": {
			second: databaseIORows().AddRow(5, appDB, 3, 30, 4, 40, 0, 0, 5, 50),
		},
		"server restarted": {
			restarted: true,
			second: databaseIORows().
				AddRow(5, appDB, 900, 9000, 900, 9000, 0, 0, 900, 9000),
		},
		"new database": {
			second: databaseIORows().AddRow(6, "NewDB", 104, 1050, 200, 400, 0, 0, 50, 100),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			collect := func(start time.Time, rows *sqlmock.Rows) {
				m.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(start, 15, 26, "16.0", 3))
				m.ExpectQuery(queryDatabaseIO).WillReturnRows(rows)
				require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
					return runInOrder(ctx, c.collectSessions, c.collectDatabaseIO)
				}))
			}

			collect(serverStart, first())
			_, ok := latency(c, appDB, "data_read")
			assert.False(t, ok, "the first read has no earlier one")

			start := serverStart
			if test.restarted {
				start = start.Add(time.Minute)
			}
			collect(start, test.second)
			for _, database := range []string{appDB, tempdb, "NewDB"} {
				got, ok := latency(c, database, "data_read")
				want, wantOK := test.wantDataRead[database]
				assert.Equal(t, wantOK, ok, database)
				assert.Equal(t, want, got, database)
			}
		})
	}
}

// The stall chart is older than the other two and never had tempdb.
func TestCollector_DatabaseIOStallHasOnlyUserDatabases(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryDatabaseIO).WillReturnRows(databaseIORows().
		AddRow(tempdbID, "tempdb", 1, 2, 3, 4, 5, 6, 7, 8).
		AddRow(5, "AppDB", 1, 2, 3, 4, 5, 6, 7, 8))
	require.NoError(t, runCycle(t, c, t.Context(), c.collectDatabaseIO))

	var stalls []string
	c.MetricStore().Read().ForEachSeries(func(metric string, labels metrix.LabelView, _ float64) {
		if metric == "database_io_stall_read" {
			database, _ := labels.Get("database")
			stalls = append(stalls, database)
		}
	})
	assert.Equal(t, []string{"AppDB"}, stalls)
}

func TestCollector_DatabaseIOFailure(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(queryDatabaseIO).WillReturnError(errors.New("access denied"))

	assert.ErrorContains(t, runCycle(t, c, t.Context(), c.collectDatabaseIO), "access denied")
}
