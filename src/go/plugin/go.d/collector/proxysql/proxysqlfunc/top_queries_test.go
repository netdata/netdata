// SPDX-License-Identifier: GPL-3.0-or-later

package proxysqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

const queryDigestColumns = "SELECT * FROM stats_mysql_query_digest WHERE 1=0"

func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	db, mock := newMockDB(t)
	var names []string
	for _, col := range digestColumns {
		names = append(names, col.dbColumn)
	}
	mock.ExpectQuery(queryDigestColumns).WillReturnRows(sqlmock.NewRows(names)).RowsWillBeClosed()
	mock.ExpectQuery(topQueriesSQL(digestColumns, "totalTime", 500)).
		WillReturnRows(sqlmock.NewRows(nil)).
		RowsWillBeClosed()

	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Module:  "proxysql",
		Methods: Methods(),
		Handler: New(testDeps{
			db: db,
		}, Config{
			Limit:   500,
			Timeout: time.Second,
		}),
		JobSelectable: true,
	})
}

func TestResolveSortColumn(t *testing.T) {
	columns := func(names ...string) funcapi.ColumnSet[digestColumn] {
		var cols []digestColumn
		for _, name := range names {
			cols = append(cols, digestColumn{
				ColumnMeta: funcapi.ColumnMeta{
					Name: name,
				},
			})
		}
		return newColumnSet(cols)
	}
	tests := map[string]struct {
		columns   funcapi.ColumnSet[digestColumn]
		requested string
		want      string
	}{
		"requested column":              {columns: columns("calls", "totalTime"), requested: "calls", want: "calls"},
		"unknown column uses totalTime": {columns: columns("calls", "totalTime"), requested: "bad", want: "totalTime"},
		"no request uses totalTime":     {columns: columns("calls", "totalTime"), want: "totalTime"},
		"no totalTime uses calls":       {columns: columns("query", "calls"), requested: "bad", want: "calls"},
		"neither uses the first column": {columns: columns("query", "schema"), want: "query"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveSortColumn(tc.requested, tc.columns))
		})
	}
}

func TestTopQueriesSQL(t *testing.T) {
	cols := []digestColumn{
		{ColumnMeta: funcapi.ColumnMeta{
			Name: "query",
		}, dbColumn: "digest_text"},
		{ColumnMeta: funcapi.ColumnMeta{
			Name: "totalTime",
		}, dbColumn: "sum_time", expr: "sum_time/1000.0"},
	}

	query := topQueriesSQL(cols, "totalTime", 500)

	assert.Contains(t, query, "SELECT digest_text AS `query`, sum_time/1000.0 AS `totalTime`")
	assert.Contains(t, query, "FROM stats_mysql_query_digest")
	assert.Contains(t, query, "ORDER BY `totalTime` DESC")
	assert.Contains(t, query, "LIMIT 500")
}

func TestTopQueries(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(queryDigestColumns).
		WillReturnRows(sqlmock.NewRows([]string{"DIGEST_TEXT", "count_star", "sum_time", "first_seen", "not_used"})).
		RowsWillBeClosed()
	h := New(testDeps{
		db: db,
	}, Config{
		Timeout: time.Second,
		Limit:   7,
	})
	params, err := h.MethodParams(t.Context(), topQueriesMethodID)
	require.NoError(t, err)
	require.NotEmpty(t, params)

	// Handle reuses the discovered columns, selects only those ProxySQL has, and applies the sort and the limit.
	mock.ExpectQuery("SELECT digest_text AS `query`, count_star AS `calls`, sum_time/1000.0 AS `totalTime`, first_seen*1000 AS `firstSeen` FROM stats_mysql_query_digest ORDER BY `calls` DESC LIMIT 7").
		WillReturnRows(sqlmock.NewRows([]string{"query", "calls", "totalTime", "firstSeen"}).
			AddRow("SELECT ?", 24, 7.5, 1797627936000).
			AddRow(nil, nil, nil, nil)).
		RowsWillBeClosed()
	resp := h.Handle(t.Context(), topQueriesMethodID, funcapi.ResolvedParams{
		paramSort: {Options: []funcapi.ParamOption{{ID: "calls"}}},
	})

	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(
		t,
		[][]any{{"SELECT ?", int64(24), 7.5, int64(1797627936000)}, {"", int64(0), float64(0), int64(0)}},
		resp.Data,
	)
	assert.Equal(t, "totalTime", resp.DefaultSortColumn)
	assert.Equal(t, params, resp.RequiredParams)
}

func TestTopQueries_TruncatesQueryText(t *testing.T) {
	db, mock := newMockDB(t)
	mock.ExpectQuery(queryDigestColumns).WillReturnRows(sqlmock.NewRows([]string{"digest_text"})).RowsWillBeClosed()
	long := make([]byte, maxQueryTextLength+100)
	for i := range long {
		long[i] = 'a'
	}
	mock.ExpectQuery("SELECT digest_text AS `query` FROM stats_mysql_query_digest ORDER BY `query` DESC LIMIT 1").
		WillReturnRows(sqlmock.NewRows([]string{"query"}).AddRow(string(long))).RowsWillBeClosed()

	resp := New(testDeps{
		db: db,
	}, Config{
		Timeout: time.Second,
		Limit:   1,
	}).Handle(t.Context(), topQueriesMethodID, nil)

	require.Equal(t, 200, resp.Status, resp.Message)
	require.Len(t, resp.Data, 1)
	assert.LessOrEqual(t, len(resp.Data.([][]any)[0][0].(string)), maxQueryTextLength)
}

func TestTopQueries_Errors(t *testing.T) {
	tests := map[string]struct {
		prepare    func(mock sqlmock.Sqlmock)
		wantStatus int
	}{
		"column discovery fails": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta(queryDigestColumns)).WillReturnError(errors.New("no such table"))
			},
			wantStatus: 500,
		},
		"no known columns": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta(queryDigestColumns)).
					WillReturnRows(sqlmock.NewRows([]string{"unknown"})).
					RowsWillBeClosed()
			},
			wantStatus: 500,
		},
		"digest query times out": {
			prepare: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(regexp.QuoteMeta(queryDigestColumns)).
					WillReturnRows(sqlmock.NewRows([]string{"count_star"})).
					RowsWillBeClosed()
				mock.ExpectQuery("FROM stats_mysql_query_digest ORDER BY").WillDelayFor(time.Second).
					WillReturnRows(sqlmock.NewRows([]string{"calls"}))
			},
			wantStatus: 504,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			tc.prepare(mock)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			resp := New(testDeps{
				db: db,
			}, Config{
				Limit: 10,
			}).Handle(ctx, topQueriesMethodID, nil)

			assert.Equal(t, tc.wantStatus, resp.Status, resp.Message)
		})
	}
}

func TestTopQueries_Unavailable(t *testing.T) {
	tests := map[string]struct {
		deps        Deps
		cfg         Config
		wantMessage string
	}{
		"disabled": {cfg: Config{
			Disabled: true,
		}, wantMessage: "disabled"},
		"no connection": {deps: testDeps{
			err: errors.New("not connected to ProxySQL"),
		}, wantMessage: "not connected"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := New(tc.deps, tc.cfg)

			_, err := h.MethodParams(t.Context(), topQueriesMethodID)
			require.ErrorContains(t, err, tc.wantMessage)
			resp := h.Handle(t.Context(), topQueriesMethodID, nil)
			assert.Equal(t, 503, resp.Status)
			assert.Contains(t, resp.Message, tc.wantMessage)
		})
	}
}

func TestMethodTimeout(t *testing.T) {
	h := New(nil, Config{
		Timeout: 3 * time.Second,
	}).(funcapi.MethodTimeoutHandler)

	assert.Equal(t, 3*time.Second, h.MethodTimeout(topQueriesMethodID))
	assert.Zero(t, h.MethodTimeout("unknown"))
}

type testDeps struct {
	db  *sql.DB
	err error
}

func (d testDeps) DB() (*sql.DB, error) { return d.db, d.err }

func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock
}
