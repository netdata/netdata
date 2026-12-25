// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"errors"
	"testing"
	"testing/synctest"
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

func TestTopQueries_ExtensionInAnotherSchema(t *testing.T) {
	router, mock, _ := newTestRouter(t, FunctionsConfig{})
	// The old names of the time columns must not change the name of the schema.
	expectStatementsView(mock, `my "total_exec_time"`, "total_time", false)
	mock.ExpectQuery(`s\.total_time AS .+ FROM "my ""total_exec_time"""\."pg_stat_statements" s JOIN`).
		WillReturnRows(sqlmock.NewRows(nil))

	resp := router.Handle(t.Context(), topQueriesMethodID, nil)

	assert.Equal(t, 200, resp.Status, resp.Message)
}

func TestTopQueries_ExtensionIsNotInstalled(t *testing.T) {
	router, mock, _ := newTestRouter(t, FunctionsConfig{})
	mock.ExpectQuery(statementsViewQuery).WillReturnRows(sqlmock.NewRows([]string{"nspname", "attname", "info"}))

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
		timeColumn string
		hasInfo    bool
		mock       func(mock sqlmock.Sqlmock)
		wantChoice string
		wantHelp   string
	}{
		"last reset": {
			timeColumn: "total_exec_time",
			hasInfo:    true,
			mock: func(mock sqlmock.Sqlmock) {
				reset := time.Date(2026, 12, 21, 1, 5, 9, 0, time.FixedZone("", 11*60*60))
				mock.ExpectQuery(resetQuery).WillReturnRows(sqlmock.NewRows([]string{"stats_reset"}).AddRow(reset))
			},
			wantChoice: "Calls, since 2026-12-20",
			wantHelp:   "on this node since 2026-12-20 14:05 UTC, when the statistics were last reset",
		},
		"server without the time of the last reset": {
			timeColumn: "total_time",
			mock:       func(sqlmock.Sqlmock) {},
			wantChoice: "Calls, since last reset",
			wantHelp:   "on this node since the statistics were last reset",
		},
		"time of the last reset cannot be read": {
			timeColumn: "total_exec_time",
			hasInfo:    true,
			mock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(resetQuery).WillReturnError(errors.New("permission denied"))
			},
			wantChoice: "Calls, since last reset",
			wantHelp:   "on this node since the statistics were last reset",
		},
		"time of the last reset is slow": {
			timeColumn: "total_exec_time",
			hasInfo:    true,
			mock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(resetQuery).WillDelayFor(time.Hour).WillReturnRows(sqlmock.NewRows(nil))
			},
			wantChoice: "Calls, since last reset",
			wantHelp:   "on this node since the statistics were last reset",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				router, mock, _ := newTestRouter(t, FunctionsConfig{})
				expectStatementsView(mock, "pg_catalog", test.timeColumn, test.hasInfo)
				// The time is optional, so its read follows the rows and cannot take their time.
				mock.ExpectQuery(`FROM "pg_catalog"\."pg_stat_statements" s`).WillReturnRows(sqlmock.NewRows(nil))
				test.mock(mock)

				start := time.Now()
				resp := router.Handle(t.Context(), topQueriesMethodID, nil)

				require.Equal(t, 200, resp.Status, resp.Message)
				assert.LessOrEqual(t, time.Since(start), describeTimeout)
				assert.Contains(t, resp.Help, test.wantHelp)
				require.Len(t, resp.RequiredParams, 1)
				assert.Equal(t, test.wantChoice, resp.RequiredParams[0].Options[0].Name)
				assert.NoError(t, mock.ExpectationsWereMet())
			})
		})
	}
}
