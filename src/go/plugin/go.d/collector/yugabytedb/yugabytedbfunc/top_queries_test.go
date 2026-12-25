// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestTopQueries_TimeColumnsOfTheServerVersion(t *testing.T) {
	for name, test := range map[string]struct {
		totalTimeColumn string
		want            string
	}{
		"PostgreSQL 11": {
			totalTimeColumn: "total_time",
			want: "s.total_time AS totalTime, s.mean_time AS meanTime, s.min_time AS minTime, " +
				"s.max_time AS maxTime, s.rows AS rows, s.stddev_time AS stddevTime",
		},
		"PostgreSQL 15": {
			totalTimeColumn: "total_exec_time",
			want: "s.total_exec_time AS totalTime, s.mean_exec_time AS meanTime, s.min_exec_time AS minTime, " +
				"s.max_exec_time AS maxTime, s.rows AS rows, s.stddev_exec_time AS stddevTime",
		},
	} {
		t.Run(name, func(t *testing.T) {
			router, mock, _ := newTestRouter(t, FunctionsConfig{})
			expectTimeColumn(mock, test.totalTimeColumn)
			mock.ExpectQuery(test.want).WillReturnRows(sqlmock.NewRows(columnNames(topQueriesColumns)).
				AddRow("1", "SELECT $1", "yugabyte", "app", 10, 25.5, 2.55, 1.5, 9.0, 20, 0.5))

			resp := router.Handle(t.Context(), topQueriesMethodID, nil)

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, [][]any{
				{"1", "SELECT $1", "yugabyte", "app", int64(10), 25.5, 2.55, 1.5, 9.0, int64(20), 0.5},
			}, resp.Data)
		})
	}
}

func TestTopQueries_ExtensionIsNotInstalled(t *testing.T) {
	router, mock, _ := newTestRouter(t, FunctionsConfig{})
	mock.ExpectQuery("FROM pg_attribute").WillReturnRows(sqlmock.NewRows([]string{"attname", "info"}))

	resp := router.Handle(t.Context(), topQueriesMethodID, nil)

	assert.Equal(t, 503, resp.Status)
	assert.Contains(t, resp.Message, "CREATE EXTENSION pg_stat_statements")
}

// The dashboard stacks the columns of a chart in one bar, so only a column that adds up to a total has a chart.
func TestTopQueries_ChartsOnlyTotals(t *testing.T) {
	for _, col := range topQueriesColumns {
		if col.Chart != nil {
			assert.Equal(t, funcapi.FieldSummarySum, col.Summary, col.Name)
		}
	}
}

func TestTopQueries_NamesThePeriod(t *testing.T) {
	const resetQuery = `SELECT stats_reset FROM pg_catalog\.pg_stat_statements_info`

	for name, test := range map[string]struct {
		mock       func(mock sqlmock.Sqlmock)
		wantChoice string
		wantHelp   string
	}{
		"last reset": {
			mock: func(mock sqlmock.Sqlmock) {
				expectStatementsView(mock, "total_exec_time", true)
				reset := time.Date(2026, 12, 21, 1, 5, 9, 0, time.FixedZone("", 11*60*60))
				mock.ExpectQuery(resetQuery).WillReturnRows(sqlmock.NewRows([]string{"stats_reset"}).AddRow(reset))
			},
			wantChoice: "Calls, since 2026-12-20",
			wantHelp:   "on this node since 2026-12-20 14:05 UTC, when the statistics were last reset",
		},
		"server without the time of the last reset": {
			mock: func(mock sqlmock.Sqlmock) {
				expectStatementsView(mock, "total_time", false)
			},
			wantChoice: "Calls, since last reset",
			wantHelp:   "on this node since the statistics were last reset",
		},
		"time of the last reset cannot be read": {
			mock: func(mock sqlmock.Sqlmock) {
				expectStatementsView(mock, "total_exec_time", true)
				mock.ExpectQuery(resetQuery).WillReturnError(errors.New("permission denied"))
			},
			wantChoice: "Calls, since last reset",
			wantHelp:   "on this node since the statistics were last reset",
		},
	} {
		t.Run(name, func(t *testing.T) {
			router, mock, _ := newTestRouter(t, FunctionsConfig{})
			test.mock(mock)
			mock.ExpectQuery("FROM pg_stat_statements s").WillReturnRows(sqlmock.NewRows(nil))

			resp := router.Handle(t.Context(), topQueriesMethodID, nil)

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Contains(t, resp.Help, test.wantHelp)
			require.Len(t, resp.RequiredParams, 1)
			assert.Equal(t, test.wantChoice, resp.RequiredParams[0].Options[0].Name)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
