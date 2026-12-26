// SPDX-License-Identifier: GPL-3.0-or-later

package mysqlfunc

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	testCollectorTimeout = time.Second
	testFunctionTimeout  = time.Minute
)

// serverQuery is a query that a Function sends, with the answer of the server.
type serverQuery struct {
	pattern string
	columns []string
	rows    [][]driver.Value
	delay   time.Duration
	rowErr  error // interrupts the read of the first row
}

// failRow makes the server fail with err at the first row.
func (q *serverQuery) failRow(err error) {
	q.rows = [][]driver.Value{make([]driver.Value, len(q.columns))}
	q.rowErr = err
}

func TestFunctions_TimeoutLongerThanCollectorTimeout(t *testing.T) {
	tests := map[string]struct {
		method  string
		queries []serverQuery
		slow    int // how many of the queries are slow, from the first one
		check   func(t *testing.T, data [][]any)
	}{
		"deadlock-info": {
			method:  deadlockInfoMethodID,
			queries: deadlockInfoQueries(),
			slow:    len(deadlockInfoQueries()),
			check:   func(t *testing.T, data [][]any) { assert.NotEmpty(t, data) },
		},
		"error-info": {
			method:  errorInfoMethodID,
			queries: errorInfoQueries(),
			slow:    len(errorInfoQueries()),
			check: func(t *testing.T, data [][]any) {
				assert.Equal(t, [][]any{{"digest1", "SELECT 1", "", int64(1064), "42000", "syntax error"}}, data)
			},
		},
		"top-queries": {
			method:  topQueriesMethodID,
			queries: topQueriesQueries(),
			slow:    topQueriesRowQueries,
			check: func(t *testing.T, data [][]any) {
				assert.Equal(t, [][]any{
					{"digest1", int64(5), mysqlErrorAttrEnabled, int64(1064), "42000", "syntax error"},
				}, data)
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			for i := range test.slow {
				test.queries[i].delay = 2 * testCollectorTimeout
			}

			resp, _ := handleWithServer(t, test.method, test.queries)

			require.Equal(t, 200, resp.Status, resp.Message)
			data, ok := resp.Data.([][]any)
			require.True(t, ok)
			test.check(t, data)
		})
	}
}

func TestFunctions_QueryTimeoutAnswers504(t *testing.T) {
	tests := map[string]struct {
		method  string
		queries []serverQuery
	}{
		"deadlock-info": {method: deadlockInfoMethodID, queries: deadlockInfoQueries()},
		"error-info":    {method: errorInfoMethodID, queries: errorInfoQueries()},
	}
	for name, test := range tests {
		for i, query := range test.queries {
			t.Run(fmt.Sprintf("%s/query %d", name, i+1), func(t *testing.T) {
				query.delay = time.Hour
				queries := append(test.queries[:i:i], query)

				resp, elapsed := handleWithServer(t, test.method, queries)

				assert.Equal(t, 504, resp.Status, resp.Message)
				assert.Equal(t, testFunctionTimeout, elapsed)
			})
		}
	}
}

func TestFunctions_TimeoutWhileReadingRowsAnswers504(t *testing.T) {
	tests := map[string]struct {
		method  string
		queries []serverQuery
	}{
		"deadlock-info": {method: deadlockInfoMethodID, queries: deadlockInfoQueries()},
		"error-info":    {method: errorInfoMethodID, queries: errorInfoQueries()},
		"top-queries":   {method: topQueriesMethodID, queries: topQueriesQueries()[:topQueriesRowQueries]},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.queries[len(test.queries)-1].rowErr = context.DeadlineExceeded

			resp, _ := handleWithServer(t, test.method, test.queries)

			assert.Equal(t, 504, resp.Status, resp.Message)
		})
	}
}

func TestFuncErrorInfo_FailedQueryIsNotATimeout(t *testing.T) {
	tests := map[string]struct {
		query      int
		wantStatus int
	}{
		"performance_schema setting": {query: 0, wantStatus: 500},
		"consumers":                  {query: 1, wantStatus: 503},
		"columns":                    {query: 2, wantStatus: 503},
		"rows":                       {query: 3, wantStatus: 500},
		"fallback columns":           {query: 4, wantStatus: 500},
		"fallback rows":              {query: 5, wantStatus: 500},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			queries := errorInfoQueries()[:test.query+1]
			queries[test.query].failRow(errors.New("denied"))

			resp, _ := handleWithServer(t, errorInfoMethodID, queries)

			assert.Equal(t, test.wantStatus, resp.Status, resp.Message)
		})
	}
}

// The error columns are optional: their queries share the collector timeout, so that a slow error history does not hold
// the rows of Top Queries.
func TestFuncTopQueries_SlowErrorHistoryKeepsRows(t *testing.T) {
	tests := map[string]struct {
		queries int // how many queries the server gets
		delays  map[int]time.Duration
	}{
		"consumers":        {queries: 4, delays: map[int]time.Duration{3: time.Hour}},
		"columns":          {queries: 5, delays: map[int]time.Duration{4: time.Hour}},
		"rows":             {queries: 6, delays: map[int]time.Duration{5: time.Hour}},
		"fallback columns": {queries: 7, delays: map[int]time.Duration{6: time.Hour}},
		"fallback rows":    {queries: 8, delays: map[int]time.Duration{7: time.Hour}},
		"each within the limit, but not together": {
			queries: 6,
			delays: map[int]time.Duration{
				3: 4 * testCollectorTimeout / 10,
				4: 4 * testCollectorTimeout / 10,
				5: 4 * testCollectorTimeout / 10,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			queries := topQueriesQueries()[:test.queries]
			for i, delay := range test.delays {
				queries[i].delay = delay
			}

			resp, elapsed := handleWithServer(t, topQueriesMethodID, queries)

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, [][]any{{"digest1", int64(5), mysqlErrorAttrUnavailable, nil, nil, nil}}, resp.Data)
			assert.Equal(t, testCollectorTimeout, elapsed)
		})
	}
}

func TestFuncTopQueries_FailedErrorHistoryKeepsRows(t *testing.T) {
	tests := map[string]struct {
		query int
	}{
		"consumers":        {query: 3},
		"columns":          {query: 4},
		"rows":             {query: 5},
		"fallback columns": {query: 6},
		"fallback rows":    {query: 7},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			queries := topQueriesQueries()[:test.query+1]
			queries[test.query].failRow(errors.New("denied"))

			resp, _ := handleWithServer(t, topQueriesMethodID, queries)

			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, [][]any{{"digest1", int64(5), mysqlErrorAttrUnavailable, nil, nil, nil}}, resp.Data)
		})
	}
}

// handleWithServer runs a Function against a server that expects queries, in this order, and returns the response with
// the time it took. Every Function has a longer timeout than the collector.
func handleWithServer(t *testing.T, method string, queries []serverQuery) (*funcapi.FunctionResponse, time.Duration) {
	t.Helper()
	var resp *funcapi.FunctionResponse
	var elapsed time.Duration
	synctest.Test(t, func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer func() { _ = db.Close() }()
		for _, query := range queries {
			rows := sqlmock.NewRows(query.columns).AddRows(query.rows...)
			if query.rowErr != nil {
				rows.RowError(0, query.rowErr)
			}
			mock.ExpectQuery(query.pattern).WillDelayFor(query.delay).WillReturnRows(rows)
		}
		deps := newTestDeps()
		deps.setDB(db)
		h := NewRouter(deps, nil, FunctionsConfig{
			Timeout: confopt.Duration(testCollectorTimeout),
			TopQueries: TopQueriesConfig{
				Timeout: confopt.Duration(testFunctionTimeout),
			},
			DeadlockInfo: DeadlockInfoConfig{
				Timeout: confopt.Duration(testFunctionTimeout),
			},
			ErrorInfo: ErrorInfoConfig{
				Timeout: confopt.Duration(testFunctionTimeout),
			},
		})

		start := time.Now()
		resp = h.Handle(t.Context(), method, nil)
		elapsed = time.Since(start)

		assert.NoError(t, mock.ExpectationsWereMet())
	})
	return resp, elapsed
}

func deadlockInfoQueries() []serverQuery {
	return []serverQuery{{
		pattern: "SHOW ENGINE INNODB STATUS",
		columns: []string{"Type", "Name", "Status"},
		rows:    [][]driver.Value{{"InnoDB", "", sampleDeadlockStatus}},
	}}
}

func errorInfoQueries() []serverQuery {
	return append([]serverQuery{performanceSchemaQuery()}, errorHistoryQueries()...)
}

// topQueriesRowQueries is the number of queries that read the rows. The queries for the error columns follow them.
const topQueriesRowQueries = 3

func topQueriesQueries() []serverQuery {
	return append([]serverQuery{
		performanceSchemaQuery(),
		tableColumnsQuery("DIGEST", "COUNT_STAR"),
		{
			pattern: "FROM performance_schema.events_statements_summary_by_digest",
			columns: []string{"digest", "calls"},
			rows:    [][]driver.Value{{"digest1", int64(5)}},
		},
	}, errorHistoryQueries()...)
}

func performanceSchemaQuery() serverQuery {
	return serverQuery{
		pattern: querySelectPerformanceSchema,
		columns: []string{"@@performance_schema"},
		rows:    [][]driver.Value{{"ON"}},
	}
}

// errorHistoryQueries read an error that only events_statements_history still has.
func errorHistoryQueries() []serverQuery {
	historyColumns := []string{"DIGEST", "MYSQL_ERRNO", "RETURNED_SQLSTATE", "MESSAGE_TEXT", "DIGEST_TEXT"}
	return []serverQuery{
		{
			pattern: "FROM performance_schema.setup_consumers",
			columns: []string{"NAME", "ENABLED"},
			rows: [][]driver.Value{
				{"events_statements_history", "YES"},
				{"events_statements_history_long", "YES"},
			},
		},
		tableColumnsQuery(historyColumns...),
		{
			pattern: "FROM performance_schema.events_statements_history_long WHERE",
			columns: historyColumns,
		},
		tableColumnsQuery(historyColumns...),
		{
			pattern: "FROM performance_schema.events_statements_history WHERE",
			columns: historyColumns,
			rows:    [][]driver.Value{{"digest1", int64(1064), "42000", "syntax error", "SELECT 1"}},
		},
	}
}

func tableColumnsQuery(names ...string) serverQuery {
	query := serverQuery{
		pattern: "FROM information_schema.COLUMNS",
		columns: []string{"COLUMN_NAME"},
	}
	for _, name := range names {
		query.rows = append(query.rows, []driver.Value{name})
	}
	return query
}
