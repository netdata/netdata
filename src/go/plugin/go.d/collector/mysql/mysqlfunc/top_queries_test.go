// SPDX-License-Identifier: GPL-3.0-or-later

package mysqlfunc

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMySQLMethods(t *testing.T) {
	methods := Methods()

	req := require.New(t)
	req.Len(methods, 3)

	topIdx := -1
	deadlockIdx := -1
	errorIdx := -1
	for i := range methods {
		switch methods[i].ID {
		case "top-queries":
			topIdx = i
		case "deadlock-info":
			deadlockIdx = i
		case "error-info":
			errorIdx = i
		}
	}

	req.NotEqual(-1, topIdx, "expected top-queries method")
	req.NotEqual(-1, deadlockIdx, "expected deadlock-info method")
	req.NotEqual(-1, errorIdx, "expected error-info method")

	topMethod := methods[topIdx]
	req.Equal("Top Queries", topMethod.Name)
	req.NotEmpty(topMethod.RequiredParams)

	deadlockMethod := methods[deadlockIdx]
	req.Equal("Deadlock Info", deadlockMethod.Name)
	req.Empty(deadlockMethod.RequiredParams)

	errorMethod := methods[errorIdx]
	req.Equal("Error Info", errorMethod.Name)
	req.Empty(errorMethod.RequiredParams)

	var sortParam *funcapi.ParamConfig
	for i := range topMethod.RequiredParams {
		if topMethod.RequiredParams[i].ID == "__sort" {
			sortParam = &topMethod.RequiredParams[i]
			break
		}
	}
	req.NotNil(sortParam, "expected __sort required param")
	req.NotEmpty(sortParam.Options)
}

func TestTopQueriesColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"digest", "query", "totalTime", "calls"}

	f := &funcTopQueries{}
	cs := f.columnSet(topQueriesColumns)
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

func newTestTopQueriesHandler(deps Deps) *funcTopQueries {
	td, _ := deps.(*testDeps)
	router := &router{deps: deps}
	if td != nil {
		router.cfg = td.cfg
	}
	return newFuncTopQueries(router)
}

func TestFuncTopQueries_collectData_SortFallbackAndErrorColumns(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	// performance_schema check
	mock.ExpectQuery(regexp.QuoteMeta(querySelectPerformanceSchema)).
		WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow("ON"))

	// statement summary columns detection
	mock.ExpectQuery(`(?s)SELECT COLUMN_NAME\s+FROM information_schema\.COLUMNS\s+WHERE TABLE_SCHEMA = \?\s+AND TABLE_NAME = \?`).
		WithArgs("performance_schema", "events_statements_summary_by_digest").
		WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME"}).
			AddRow("DIGEST").
			AddRow("DIGEST_TEXT").
			AddRow("COUNT_STAR").
			AddRow("SUM_TIMER_WAIT"))

	// dynamic top-queries query with fallback sort (`totalTime`)
	mock.ExpectQuery("(?s)SELECT .*FROM performance_schema\\.events_statements_summary_by_digest.*ORDER BY `totalTime` DESC.*LIMIT 500").
		WillReturnRows(sqlmock.NewRows([]string{"digest", "query", "calls", "totalTime"}).
			AddRow(nil, "SELECT 1", int64(5), float64(2.5)))

	deps := newTestDeps()
	deps.setDB(db)
	handler := newTestTopQueriesHandler(deps)

	resp := handler.collectData(context.Background(), "not-a-real-sort-column")
	require.NotNil(t, resp)
	assert.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, "totalTime", resp.DefaultSortColumn)

	data, ok := resp.Data.([][]any)
	require.True(t, ok)
	require.Len(t, data, 1)
	row := data[0]
	require.Len(t, row, 8) // 4 base columns + 4 error attribution columns
	assert.Equal(t, "SELECT 1", row[1])
	assert.Equal(t, mysqlErrorAttrNoData, row[4]) // errorAttribution
	assert.Nil(t, row[5])                         // errorNumber

	assert.NoError(t, mock.ExpectationsWereMet())
}

// The dashboard stacks the columns of a chart in one bar, so only a column that adds up to a total has a chart.
func TestTopQueries_ChartsOnlyTotals(t *testing.T) {
	for _, col := range (&funcTopQueries{}).decorateColumns(topQueriesColumns) {
		if col.Chart != nil {
			assert.Equal(t, funcapi.FieldSummarySum, col.Summary, col.Name)
		}
	}
}

func TestFuncTopQueries_NamesThePeriod(t *testing.T) {
	const startQuery = `SELECT UNIX_TIMESTAMP\(MIN\(FIRST_SEEN\)\)`
	withFirstSeen := []string{"DIGEST", "COUNT_STAR", "FIRST_SEEN"}

	tests := map[string]struct {
		columns    []string
		mockStart  func(mock sqlmock.Sqlmock)
		wantChoice string
		wantHelp   string
	}{
		"first statement": {
			columns: withFirstSeen,
			mockStart: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(startQuery).WillReturnRows(sqlmock.NewRows([]string{"start"}).AddRow("1797775509.123456"))
			},
			wantChoice: "Number of Calls, since 2026-12-20",
			wantHelp:   "since 2026-12-20 14:05 UTC, from performance_schema",
		},
		"empty table": {
			columns: withFirstSeen,
			mockStart: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(startQuery).WillReturnRows(sqlmock.NewRows([]string{"start"}).AddRow(nil))
			},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "cost the most, from performance_schema",
		},
		"zero time": {
			columns: withFirstSeen,
			mockStart: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(startQuery).WillReturnRows(sqlmock.NewRows([]string{"start"}).AddRow("0.000000"))
			},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "cost the most, from performance_schema",
		},
		"start cannot be read": {
			columns: withFirstSeen,
			mockStart: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(startQuery).WillReturnError(errors.New("denied"))
			},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "cost the most, from performance_schema",
		},
		"start is slow": {
			columns: withFirstSeen,
			mockStart: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(startQuery).WillDelayFor(time.Hour).WillReturnRows(sqlmock.NewRows(nil))
			},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "cost the most, from performance_schema",
		},
		"server without the column": {
			columns:    []string{"DIGEST", "COUNT_STAR"},
			mockStart:  func(sqlmock.Sqlmock) {},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "cost the most, from performance_schema",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				mock.ExpectQuery(regexp.QuoteMeta(querySelectPerformanceSchema)).
					WillReturnRows(sqlmock.NewRows([]string{"@@performance_schema"}).AddRow("ON"))
				names := sqlmock.NewRows([]string{"COLUMN_NAME"})
				for _, column := range test.columns {
					names.AddRow(column)
				}
				mock.ExpectQuery("FROM information_schema.COLUMNS").WillReturnRows(names)
				mock.ExpectQuery("ORDER BY `calls` DESC").WillReturnRows(sqlmock.NewRows(nil))
				test.mockStart(mock)
				deps := newTestDeps()
				deps.setDB(db)

				start := time.Now()
				resp := newTestTopQueriesHandler(deps).collectData(t.Context(), "calls")

				require.Equal(t, 200, resp.Status, resp.Message)
				assert.LessOrEqual(t, time.Since(start), periodReadTimeout)
				assert.Contains(t, resp.Help, test.wantHelp)
				require.Len(t, resp.RequiredParams, 1)
				assert.Equal(t, test.wantChoice, resp.RequiredParams[0].Options[0].Name)
				assert.NoError(t, mock.ExpectationsWereMet())
			})
		})
	}
}

// The Functions controller turns a MethodParams error into a generic 503, so only a lasting condition may return one.
func TestFuncTopQueries_DiscoveryFailure(t *testing.T) {
	fail := func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("connection lost")) }
	hang := func(q *sqlmock.ExpectedQuery) { q.WillReturnRows(sqlmock.NewRows(nil)).WillDelayFor(10 * time.Second) }

	tests := map[string]struct {
		performanceSchema string                         // empty: the query of the setting is the one that breaks
		breakQuery        func(q *sqlmock.ExpectedQuery) // nil: no query breaks
		wantParamsError   bool
		wantStatus        int
	}{
		"performance_schema query fails":     {breakQuery: fail, wantStatus: 500},
		"performance_schema query times out": {breakQuery: hang, wantStatus: 504},
		"columns query fails":                {performanceSchema: "ON", breakQuery: fail, wantStatus: 500},
		"columns query times out":            {performanceSchema: "ON", breakQuery: hang, wantStatus: 504},
		"performance_schema is off":          {performanceSchema: "OFF", wantParamsError: true, wantStatus: 503},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer func() { _ = db.Close() }()
			for range 2 { // MethodParams, then Handle
				query := mock.ExpectQuery(querySelectPerformanceSchema)
				if test.performanceSchema != "" {
					query.WillReturnRows(sqlmock.NewRows([]string{"value"}).AddRow(test.performanceSchema))
				}
				if test.performanceSchema == "ON" {
					query = mock.ExpectQuery("FROM information_schema.COLUMNS")
				}
				if test.breakQuery != nil {
					test.breakQuery(query)
				}
			}
			deps := newTestDeps()
			deps.setDB(db)
			deps.cfg.TopQueries.Timeout = confopt.Duration(100 * time.Millisecond)
			h := NewRouter(deps, nil, deps.cfg)

			params, err := h.MethodParams(t.Context(), topQueriesMethodID)
			assert.Equal(t, test.wantParamsError, err != nil, "MethodParams error: %v", err)
			assert.Nil(t, params)

			params = funcapi.MergeParamConfigs(topQueriesFunctionConfig().RequiredParams, params)
			resp := h.Handle(t.Context(), topQueriesMethodID, funcapi.ResolveParams(params, nil))
			assert.Equal(t, test.wantStatus, resp.Status, resp.Message)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
