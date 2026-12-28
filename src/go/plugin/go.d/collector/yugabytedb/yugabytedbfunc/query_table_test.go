// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"cmp"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestQueryTable_Rows(t *testing.T) {
	router, mock, _ := newTestRouter(t, FunctionsConfig{})
	mock.ExpectQuery("FROM pg_catalog.pg_stat_activity").WillReturnRows(sqlmock.NewRows(columnNames(runningQueriesColumns)).
		AddRow("1", strings.Repeat("x", 5000), "yugabyte", "app", "active", "Cpu", "OnCpu_Active", "api",
			"192.0.2.1/32", "2026-01-02T03:04:05.678", 3.5).
		AddRow("2", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)).
		RowsWillBeClosed()

	resp := router.Handle(t.Context(), runningQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status, resp.Message)
	longQuery := strings.Repeat("x", maxQueryTextLength-3) + "..."
	assert.Equal(t, [][]any{
		{
			"1", longQuery, "yugabyte", "app", "active", "Cpu", "OnCpu_Active", "api",
			"192.0.2.1/32", "2026-01-02T03:04:05.678", 3.5,
		},
		{"2", "", "", "", "", "", "", "", "", "", 0.0},
	}, resp.Data)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestQueryTable_SortColumn(t *testing.T) {
	for name, test := range map[string]struct {
		requested string
		want      string
	}{
		"not requested":     {want: "totalTime"},
		"sort option":       {requested: "calls", want: "calls"},
		"not a sort option": {requested: "minTime", want: "totalTime"},
		"not a column":      {requested: "1; DROP TABLE t", want: "totalTime"},
	} {
		t.Run(name, func(t *testing.T) {
			router, mock, _ := newTestRouter(t, FunctionsConfig{})
			expectTimeColumn(mock, "total_exec_time")
			mock.ExpectQuery("ORDER BY " + test.want + " DESC NULLS LAST").WillReturnRows(sqlmock.NewRows(nil))

			resp := router.Handle(t.Context(), topQueriesMethodID, funcapi.ResolvedParams{
				paramSort: {
					Options: []funcapi.ParamOption{{Column: test.requested}},
				},
			})

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, test.want, resp.DefaultSortColumn)
		})
	}
}

func TestQueryTable_RowLimit(t *testing.T) {
	for name, test := range map[string]struct {
		limit int
		want  int
	}{
		"configured":     {limit: 7, want: 7},
		"not configured": {want: DefaultQueryLimit},
		"negative":       {limit: -1, want: DefaultQueryLimit},
	} {
		t.Run(name, func(t *testing.T) {
			router, mock, _ := newTestRouter(t, FunctionsConfig{
				TopQueries: QueryConfig{
					Limit: test.limit,
				},
			})
			expectTimeColumn(mock, "total_exec_time")
			mock.ExpectQuery("LIMIT").WithArgs(test.want).WillReturnRows(sqlmock.NewRows(nil))

			resp := router.Handle(t.Context(), topQueriesMethodID, nil)

			assert.Equal(t, 200, resp.Status, resp.Message)
		})
	}
}

func TestQueryTable_Errors(t *testing.T) {
	const slowQuery = time.Minute
	const short = 10 * time.Millisecond

	for name, test := range map[string]struct {
		cfg         FunctionsConfig
		jobTimeout  time.Duration
		openErr     error
		mock        func(sqlmock.Sqlmock)
		wantStatus  int
		wantMessage string
	}{
		"disabled": {
			cfg: FunctionsConfig{
				RunningQueries: QueryConfig{
					Disabled: true,
				},
			},
			wantStatus:  503,
			wantMessage: "running-queries function has been disabled in configuration",
		},
		"no DSN": {
			openErr:     ErrDSNNotSet,
			wantStatus:  400,
			wantMessage: "SQL DSN is not set",
		},
		"cannot connect": {
			openErr:     errors.New("connection refused"),
			wantStatus:  503,
			wantMessage: "connection refused",
		},
		"own timeout": {
			cfg: FunctionsConfig{
				RunningQueries: QueryConfig{
					Timeout: confopt.Duration(short),
				},
			},
			mock: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT").WillDelayFor(slowQuery).WillReturnRows(sqlmock.NewRows(nil))
			},
			wantStatus:  504,
			wantMessage: "query timed out",
		},
		"job timeout": {
			jobTimeout: short,
			mock: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT").WillDelayFor(slowQuery).WillReturnRows(sqlmock.NewRows(nil))
			},
			wantStatus:  504,
			wantMessage: "query timed out",
		},
		"query error": {
			mock: func(m sqlmock.Sqlmock) {
				m.ExpectQuery("SELECT").WillReturnError(errors.New("permission denied"))
			},
			wantStatus:  500,
			wantMessage: "query failed: permission denied",
		},
		"error while reading rows": {
			mock: func(m sqlmock.Sqlmock) {
				names := columnNames(runningQueriesColumns)
				m.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRows(names).
					AddRow(make([]driver.Value, len(names))...).
					RowError(0, errors.New("node is down")))
			},
			wantStatus:  500,
			wantMessage: "query failed: rows iteration error: node is down",
		},
	} {
		t.Run(name, func(t *testing.T) {
			router, mock, deps := newTestRouterWithTimeout(t, test.cfg, cmp.Or(test.jobTimeout, testTimeout))
			deps.err = test.openErr
			if test.mock != nil {
				test.mock(mock)
			}

			resp := router.Handle(t.Context(), runningQueriesMethodID, nil)

			assert.Equal(t, test.wantStatus, resp.Status)
			assert.Equal(t, test.wantMessage, resp.Message)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func columnNames(columns []queryColumn) []string {
	names := make([]string, 0, len(columns))
	for _, col := range columns {
		names = append(names, col.Name)
	}
	return names
}
