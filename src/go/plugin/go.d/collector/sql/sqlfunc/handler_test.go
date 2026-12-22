// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type testDeps struct {
	db       *sql.DB
	shutdown context.Context
}

func (d testDeps) AcquireDB() (*sql.DB, context.Context, func()) { return d.db, d.shutdown, func() {} }

func (testDeps) Warningf(string, ...any) {}

func TestMethods(t *testing.T) {
	methods := Methods("pg_main", []Config{
		{ID: "active-queries", Query: "SELECT 1"},
		{ID: "roles", Name: "All roles", Description: "Every role.", Query: "SELECT 2"},
	})

	assert.Equal(t, []funcapi.FunctionConfig{
		{
			ID:           "pg_main:active-queries",
			Name:         "Active Queries",
			Help:         "Execute SQL query: active-queries",
			UpdateEvery:  10,
			RequireCloud: true,
		},
		{
			ID:           "pg_main:roles",
			Name:         "All roles",
			Help:         "Every role.",
			UpdateEvery:  10,
			RequireCloud: true,
		},
	}, methods)
}

func TestHandler_Handle(t *testing.T) {
	numbers := func(n int) *sqlmock.Rows {
		rows := sqlmock.NewRows([]string{"n"})
		for i := range n {
			rows.AddRow(i)
		}
		return rows
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()

	tests := map[string]struct {
		function    Config // the job's only Function
		noTimeout   bool   // neither the Function nor the job sets one
		method      string // "job:test" when empty
		noDB        bool
		shutdown    context.Context
		result      func(*sqlmock.ExpectedQuery) // nil when no query may run
		wantStatus  int
		wantMessage string
		check       func(*testing.T, *funcapi.FunctionResponse)
	}{
		"job is stopping": {
			shutdown:    stopped,
			wantStatus:  503,
			wantMessage: "shutting down",
		},
		"job is not connected": {
			noDB:        true,
			wantStatus:  503,
			wantMessage: "not initialized",
		},
		"unknown function": {
			method:      "job:other",
			wantStatus:  404,
			wantMessage: "unknown function: other",
		},
		"rows": {
			function: Config{
				Description: "Test query",
			},
			result: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(1, "Alice").AddRow(2, nil))
			},
			wantStatus: 200,
			check: func(t *testing.T, resp *funcapi.FunctionResponse) {
				assert.Equal(t, "Test query", resp.Help)
				assert.Equal(t, [][]any{{int64(1), "Alice"}, {int64(2), nil}}, resp.Data)
				assert.Len(t, resp.Columns, 2)
				assert.Empty(t, resp.DefaultSortColumn)
			},
		},
		"configured limit": {
			function: Config{
				Limit: 2,
			},
			result:     func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(numbers(5)) },
			wantStatus: 200,
			check:      func(t *testing.T, resp *funcapi.FunctionResponse) { assert.Len(t, resp.Data, 2) },
		},
		"default limit": {
			result:     func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(numbers(defaultLimit + 1)) },
			wantStatus: 200,
			check:      func(t *testing.T, resp *funcapi.FunctionResponse) { assert.Len(t, resp.Data, defaultLimit) },
		},
		"default sort": {
			function: Config{
				DefaultSort: "n",
			},
			result:     func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(numbers(1)) },
			wantStatus: 200,
			check:      func(t *testing.T, resp *funcapi.FunctionResponse) { assert.Equal(t, "n", resp.DefaultSortColumn) },
		},
		"default sort by a column that is not in the result": {
			function: Config{
				DefaultSort: "other",
			},
			result:     func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(numbers(1)) },
			wantStatus: 200,
			check:      func(t *testing.T, resp *funcapi.FunctionResponse) { assert.Empty(t, resp.DefaultSortColumn) },
		},
		"query fails": {
			result:      func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("no such table")) },
			wantStatus:  500,
			wantMessage: "query failed: no such table",
		},
		"reading rows fails": {
			result: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(numbers(2).RowError(1, errors.New("connection lost")))
			},
			wantStatus:  500,
			wantMessage: "row iteration failed: connection lost",
		},
		"a row after the limit fails": {
			function: Config{
				Limit: 1,
			},
			result: func(q *sqlmock.ExpectedQuery) {
				q.WillReturnRows(numbers(3).RowError(1, errors.New("division by zero")))
			},
			wantStatus: 200,
			check:      func(t *testing.T, resp *funcapi.FunctionResponse) { assert.Equal(t, [][]any{{int64(0)}}, resp.Data) },
		},
		"query exceeds the function timeout": {
			function: Config{
				Timeout: confopt.Duration(10 * time.Millisecond),
			},
			result: func(q *sqlmock.ExpectedQuery) {
				q.WillDelayFor(time.Minute).WillReturnRows(numbers(1))
			},
			wantStatus:  504,
			wantMessage: "query timeout after 10ms",
		},
		"no timeout": {
			noTimeout:  true,
			result:     func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(numbers(1)) },
			wantStatus: 200,
			check:      func(t *testing.T, resp *funcapi.FunctionResponse) { assert.Len(t, resp.Data, 1) },
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer func() { _ = db.Close() }()

			deps := testDeps{
				db:       db,
				shutdown: context.Background(),
			}
			if tc.noDB {
				deps.db = nil
			}
			if tc.shutdown != nil {
				deps.shutdown = tc.shutdown
			}
			method := "job:test"
			if tc.method != "" {
				method = tc.method
			}
			if tc.result != nil {
				tc.result(mock.ExpectQuery("SELECT data"))
			}
			tc.function.ID, tc.function.Query = "test", "SELECT data"

			jobTimeout := 5 * time.Second
			if tc.noTimeout {
				jobTimeout = 0
			}
			resp := New(deps, []Config{tc.function}, jobTimeout).Handle(t.Context(), method, nil)

			assert.Equal(t, tc.wantStatus, resp.Status)
			assert.Contains(t, resp.Message, tc.wantMessage)
			if tc.check != nil {
				tc.check(t, resp)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
