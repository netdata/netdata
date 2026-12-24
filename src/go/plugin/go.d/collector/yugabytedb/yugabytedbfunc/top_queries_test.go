// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"testing"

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
	mock.ExpectQuery("FROM pg_attribute").WillReturnRows(sqlmock.NewRows([]string{"attname"}))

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
