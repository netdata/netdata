// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func callPlanHistory(ctx context.Context, db Queryer, cfg FunctionsConfig, args ...string) *funcapi.FunctionResponse {
	return newRouter(&testDeps{
		db: db,
	}, logger.New(), cfg).HandleRaw(ctx, funcapi.RawMethodRequest{
		Method: planHistoryMethodID,
		Args:   args,
	})
}

// planHistoryRows returns the rows by column name.
func planHistoryRows(t *testing.T, response *funcapi.FunctionResponse) []map[string]any {
	t.Helper()
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, funcapi.ValidateRowLinks(response.RowLinks, response.Columns, response.RequiredParams))
	rows := make([]map[string]any, 0)
	for _, values := range response.Data.([][]any) {
		require.Len(t, values, len(response.Columns))
		row := make(map[string]any)
		for name, column := range response.Columns {
			row[name] = values[column.(map[string]any)["index"].(int)]
		}
		rows = append(rows, row)
	}
	return rows
}

// expectPlanRuns expects the statement for the runs of a database. Each element is a query that changed its plan.
func expectPlanRuns(mock sqlmock.Sqlmock, database string, queries ...planRunsRows) {
	rows := sqlmock.NewRows([]string{
		"query_id", "shape", "plan_id", "interval", "first_end", "last_end", "longest", "last",
		"runs", "duration", "cpu", "reads", "row_count",
	})
	for _, q := range queries {
		for _, r := range q.runs {
			rows.AddRow(append([]driver.Value{q.queryID}, r...)...)
		}
	}
	mock.ExpectQuery(`FROM \[` + database + `\].+query_store_runtime_stats.+ORDER BY p.query_id`).WillReturnRows(rows)
}

type planRunsRows struct {
	queryID int64
	runs    [][]driver.Value
}

// changedPlan is a query with one run of 1 ms with plan 2 at 1000 ms, and then runs with plan 3 at the given time.
func changedPlan(queryID, milliseconds, runs int64, duration float64) planRunsRows {
	first, change := time.UnixMilli(1000), time.UnixMilli(milliseconds)
	total := duration * float64(runs)
	return planRunsRows{
		queryID: queryID,
		runs: [][]driver.Value{
			{"0x01", 2, 1, first, first, 1000, 1000, 1, 1.0, 1.0, 1.0, 1.0},
			{"0x02", 3, 2, change, change, 1000, 1000, runs, total, total, total, total},
		},
	}
}

// expectChangedQueries expects the statement for the texts of the queries. Each row has an ID, a hash, a text and a
// procedure.
func expectChangedQueries(mock sqlmock.Sqlmock, database string, queries ...[]driver.Value) *sqlmock.ExpectedQuery {
	rows := sqlmock.NewRows([]string{"query_id", "hash", "text", "procedure", "statement_id"})
	for _, q := range queries {
		rows.AddRow(append(q, q[0])...)
	}
	return mock.ExpectQuery(`FROM \[` + database + `\].+query_store_query_text`).WillReturnRows(rows)
}

func TestQueryPlanAndPlanHistory_MetadataDocumentsFunctions(t *testing.T) {
	data, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)

	implemented := map[string]*funcapi.FunctionResponse{
		queryPlanMethodID: {
			Columns: queryPlanColumnSet().BuildColumns(),
		},
		planHistoryMethodID: {
			Columns: funcapi.Columns(planHistoryColumns, func(c planHistoryColumn) funcapi.ColumnMeta { return c.ColumnMeta }).
				BuildColumns(),
		},
	}
	var functions []collecttest.ImplementedFunction
	for _, method := range Methods() {
		response, ok := implemented[method.ID]
		if !ok {
			continue
		}
		columns, err := collecttest.FunctionResponseColumns(response)
		require.NoError(t, err)
		functions = append(functions, collecttest.ImplementedFunction{
			ID:             method.ID,
			PublicName:     funcapi.FunctionName("mssql", method),
			Parameters:     method.RequiredParams,
			AcceptedParams: method.AcceptedParams,
			Columns:        columns,
		})
	}
	documented := slices.DeleteFunc(module.Functions, func(f collecttest.MetadataFunction) bool {
		return implemented[f.ID] == nil
	})
	assert.NoError(t, collecttest.CheckMetadataFunctionsMatch(documented, functions, true))
}

// Count attempts too. An unexpected optional read can fail without failing the Function.
type planHistoryDB struct {
	*sql.DB
	reads int
}

func (db *planHistoryDB) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db.reads++
	return db.DB.QueryContext(ctx, query, args...)
}

func (db *planHistoryDB) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	db.reads++
	return db.DB.QueryRowContext(ctx, query, args...)
}

// Only the discovery queries may use the pool. The selected query stays on its database connection.
type planHistoryLease struct {
	*testDeps
	conn Queryer
}

func (d planHistoryLease) WithFunctionConnection(_ context.Context, read func(Queryer, ServerInfo)) error {
	read(d.conn, d.info)
	return nil
}

func TestPlanHistory_UnchangedQueryUsesSameConnection(t *testing.T) {
	pool, discovery, err := sqlmock.New()
	require.NoError(t, err)
	defer pool.Close()
	conn, reads, err := sqlmock.New()
	require.NoError(t, err)
	defer conn.Close()
	expectQueryHistoryDatabases(discovery, "shop")
	reads.ExpectQuery("WHERE one.query_id = @query").WillReturnRows(sqlmock.NewRows(make([]string, 13)))
	expectChangedQueries(reads, "shop", []driver.Value{7, "0xAA", "SELECT 1", ""}).WithArgs(7)
	router := newRouter(planHistoryLease{testDeps: &testDeps{db: pool}, conn: conn}, logger.New(), FunctionsConfig{})
	response := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: planHistoryMethodID, Args: []string{"statement:" + statementID("shop", 7)},
	})
	assert.Equal(t, planHistoryUnchanged, planHistoryRows(t, response)[0]["Query"])
	assert.NoError(t, discovery.ExpectationsWereMet())
	assert.NoError(t, reads.ExpectationsWereMet())
}

func TestPlanHistory(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	expectQueryHistoryDatabases(mock, "sales", "secret", "shop")
	const start = 1_749_990_000_000
	expectPlanRuns(
		mock,
		"sales",
		changedPlan(1, start+1000, 5, 2),
		changedPlan(2, start+1000, 5, 0),
		changedPlan(3, start+1000, 5, 1),
	)
	expectChangedQueries(
		mock,
		"sales",
		[]driver.Value{3, "0xAB", "SELECT 3", ""},
		[]driver.Value{1, "0xAA", "SELECT 1", ""},
	)
	mock.ExpectQuery(`FROM \[secret\]`).WillReturnError(errNoUser)
	at := func(milliseconds int64) time.Time { return time.UnixMilli(start + milliseconds) }
	expectPlanRuns(mock, "shop", planRunsRows{
		queryID: 70,
		runs: [][]driver.Value{
			// To the new plan, back and to the new plan again. The way back saved time, so the limit leaves it out.
			{"0x03", 4, 1, at(1000), at(1000), 1500, 1500, 60, 90.0, 60.0, 600.0, 180.0},
			{"0x04", 5, 2, at(5000), at(5000), 1500, 1500, 4, 42.0, 36.0, 3200.0, 120.0},
			{"0x03", 4, 3, at(9000), at(9000), 1500, 1500, 40, 60.0, 40.0, 400.0, 120.0},
			{"0x04", 5, 4, at(13000), at(13000), 1500, 1500, 6, 63.0, 54.0, 4800.0, 180.0},
		},
	})
	expectChangedQueries(mock, "shop", []driver.Value{70, "0xAC", testPlanQuery, "dbo.find_customer"})
	counted := &planHistoryDB{
		DB: db,
	}
	response := callPlanHistory(t.Context(), counted, FunctionsConfig{
		PlanHistory: PlanHistoryConfig{
			Limit: 2,
		},
	}, "after:1749990000", "before:1749993600")

	rows := planHistoryRows(t, response)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, 7, counted.reads, "support, database list, runs of each database, texts for the two with changes")
	require.Len(t, rows, 3)
	assert.Equal(t, missingDatabaseAccess("monitoring", planHistoryName).of("secret"), rows[0]["Query"])
	assert.Equal(t, map[string]any{"severity": "warning"}, rows[0][rowOptionsColumn])
	assert.Equal(t, noStatementID, rows[0][statementIDColumn])
	assert.Equal(t, map[string]any{
		"Last Change":             int64(start + 13000),
		"Query":                   testPlanQuery,
		"Database":                "shop",
		"Procedure":               "dbo.find_customer",
		"Extra CPU":               80.0,
		"Extra Time":              90.0,
		"Extra Reads":             int64(7900),
		"Duration Before":         1.5,
		"Duration After":          10.5,
		"CPU Before":              1.0,
		"CPU After":               9.0,
		"Reads Before":            10.0,
		"Reads After":             800.0,
		"Rows Before":             3.0,
		"Rows After":              30.0,
		"Runs Before":             int64(100),
		"Runs After":              int64(10),
		"Changes":                 int64(2),
		"Note":                    nil,
		"Query Hash":              "0xAC",
		"Query ID":                int64(70),
		"Previous Plan Hash":      "0x03",
		"Plan Hash":               "0x04",
		"Previous Plan ID":        int64(4),
		"Plan ID":                 int64(5),
		rowOptionsColumn:          map[string]any{"severity": "normal"},
		rowIDColumn:               "change:shop:70:0x03:0x04",
		statementIDColumn:         statementID("shop", 70),
		planIDColumn:              "5",
		planHistoryPreviousPlanID: "4",
	}, rows[1])
	assert.Equal(t, "SELECT 1", rows[2]["Query"])
	assert.Empty(t, response.DefaultSortColumn, "the dashboard would sort again, and put the warnings last")
	assert.Equal(t, []funcapi.ParamOption{
		{
			ID:      planHistoryAllQueries,
			Name:    "All queries",
			Default: true,
		},
		{
			ID:   statementID("shop", 70),
			Name: oneLine(testPlanQuery, queryPlanLabelLength) + " · shop",
		},
		{
			ID:   statementID("sales", 1),
			Name: "SELECT 1 · sales",
		},
	}, response.RequiredParams[1].Options)
	require.Len(t, response.RowLinks, 2)
	for i, column := range []string{planIDColumn, planHistoryPreviousPlanID} {
		link := response.RowLinks[i]
		assert.Equal(t, queryPlanFunction, link.Function)
		assert.Equal(t, []funcapi.RowLinkSelection{
			{Param: funcapi.JobParamID, Selection: funcapi.JobParamID},
			{Param: paramStatement, Column: statementIDColumn},
			{Param: paramPlan, Column: column},
		}, link.Selections)
	}
}

// The runs of a plan that came back within an interval are not counted. Without them there is nothing to rank by.
func TestPlanHistory_RowsWithoutAveragesComeLast(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "sales", "shop")
	at := func(milliseconds int64) time.Time { return time.UnixMilli(milliseconds) }
	expectPlanRuns(mock, "sales", planRunsRows{
		queryID: 1,
		runs: [][]driver.Value{
			{"0x01", 2, 1, at(1000), at(9000), 1000, 1000, 6, 6.0, 6.0, 6.0, 6.0},
			{"0x02", 3, 1, at(4000), at(5000), 1000, 1000, 5, 10.0, 10.0, 10.0, 10.0},
		},
	})
	expectChangedQueries(mock, "sales", []driver.Value{1, "0xAA", "came back", ""})
	expectPlanRuns(mock, "shop", changedPlan(1, 4000, 5, 0))
	expectChangedQueries(mock, "shop", []driver.Value{1, "0xAA", "faster", ""})

	rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{}, "after:2", "before:6"))

	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, rows, 2)
	assert.Equal(t, []any{"faster", "came back"}, []any{rows[0]["Query"], rows[1]["Query"]})
	assert.Nil(t, rows[0]["Note"])
	assert.Equal(t, planHistoryMixedNote, rows[1]["Note"])
	assert.Equal(t, int64(0), rows[1]["Runs Before"])
	for _, column := range []string{"Extra CPU", "Extra Time", "Extra Reads", "Duration Before", "CPU Before", "Reads Before", "Rows Before"} {
		assert.Nil(t, rows[1][column], column)
	}
	assert.Equal(t, 2.0, rows[1]["Duration After"])
}

func TestPlanFunctions_TruncatedQuery(t *testing.T) {
	const prefix = "SELECT * FROM t WHERE other = @id AND id = "
	for name, tc := range map[string]struct {
		start, rest string
		constant    string
		want        string
	}{
		"number":            {"7", "12345", "(7)", "?"},
		"exponent":          {"7e-", "12345", "(7)", "?"},
		"group":             {"-(7  ", "  ) OPTION (RECOMPILE)", "(7)", "?"},
		"escaped quote":     {"N'abc'", "'def'", "N'abc'", "?"},
		"hex":               {"0xAB", "CDEF12", "0xAB", "?"},
		"complete at limit": {"7", "   ", "(7)", "7"},
	} {
		t.Run(name, func(t *testing.T) {
			visible := prefix + strings.Repeat(" ", maxQueryTextLength-3-len(prefix)-len(tc.start)) + tc.start
			query := visible + tc.rest
			if len(query) > maxQueryTextLength {
				query = query[:maxQueryTextLength+1] // SQL reads one extra character.
				visible += "..."
			} else {
				visible = query
			}
			xml := strings.ReplaceAll(testPlanXML(t), "=[@email]", "="+tc.constant)
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			expectQueryHistoryDatabases(mock, "shop")
			expectStatementText(mock, 70, query)
			expectPlanText(mock, 9, xml)
			expectListedStatements(mock, "shop")
			response := callQueryPlan(t.Context(), db, QueryPlanConfig{}, statementID("shop", 70), "")
			require.Equal(t, 200, response.Status, response.Message)
			assert.True(t, strings.HasPrefix(response.Help, "Query: "+visible+"\n"))
			data, err := json.Marshal(response.Data)
			require.NoError(t, err)
			assert.Contains(t, string(data), "customers.email,0) = "+tc.want)

			expectQueryHistoryDatabases(mock, "shop")
			expectPlanRuns(mock, "shop", changedPlan(70, 4000, 5, 2))
			expectChangedQueries(mock, "shop", []driver.Value{70, "0xAA", query, ""})
			rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{}, "after:2", "before:6"))
			require.NoError(t, mock.ExpectationsWereMet())
			require.Len(t, rows, 1)
			assert.Equal(t, visible, rows[0]["Query"])
		})
	}
}

func TestPlanHistory_Sort(t *testing.T) {
	// After the change, each query has 5 runs that need more than the run of 1 before it.
	changed := func(queryID, milliseconds int64, duration, cpu, reads float64) planRunsRows {
		q := changedPlan(queryID, milliseconds, 5, 0)
		copy(q.runs[1][8:], []driver.Value{duration, cpu, reads})
		return q
	}
	for name, tc := range map[string]struct {
		args []string
		want []any
	}{
		"default":     {nil, []any{"lost its index", "reads more", "waited"}},
		"Extra CPU":   {[]string{"__sort:Extra CPU"}, []any{"lost its index", "reads more", "waited"}},
		"Extra Time":  {[]string{"__sort:Extra Time"}, []any{"waited", "lost its index", "reads more"}},
		"Extra Reads": {[]string{"__sort:Extra Reads"}, []any{"reads more", "lost its index", "waited"}},
		"Last Change": {[]string{"__sort:Last Change"}, []any{"reads more", "waited", "lost its index"}},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			expectQueryHistoryDatabases(mock, "sales", "shop")
			expectPlanRuns(mock, "sales", changed(1, 3000, 50, 50, 500), changed(2, 4000, 900, 1, 5))
			expectChangedQueries(
				mock,
				"sales",
				[]driver.Value{1, "0xAA", "lost its index", ""},
				[]driver.Value{2, "0xAB", "waited", ""},
			)
			expectPlanRuns(mock, "shop", changed(1, 5000, 6, 6, 9000))
			expectChangedQueries(mock, "shop", []driver.Value{1, "0xAC", "reads more", ""})

			response := callPlanHistory(t.Context(), db, FunctionsConfig{
				QueryPlan: QueryPlanConfig{
					Disabled: true,
				},
			}, append(tc.args, "after:2", "before:6")...)

			var got []any
			for _, row := range planHistoryRows(t, response) {
				got = append(got, row["Query"])
			}
			assert.Equal(t, tc.want, got)
			assert.Empty(t, response.RowLinks, "Query Plan is turned off")
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// A row of Query History opens the plan changes of its query.
func TestPlanHistory_OneQuery(t *testing.T) {
	const selectedRuns = `WHERE one.query_id = @query`
	for name, tc := range map[string]struct {
		statement   string
		prepare     func(sqlmock.Sqlmock)
		want        []any // values of the column Query
		wantStatus  int
		wantMessage string
	}{
		"with changes": {
			statement: statementID("shop", 7),
			prepare: func(m sqlmock.Sqlmock) {
				runs := sqlmock.NewRows(make([]string, 13))
				for _, r := range changedPlan(8, 4000, 5, 2).runs {
					runs.AddRow(append([]driver.Value{8}, r...)...)
				}
				m.ExpectQuery(`FROM \[shop\].+` + selectedRuns).WithArgs(sql.Named("query", 7)).WillReturnRows(runs)
				expectChangedQueries(m, "shop", []driver.Value{8, "0xAA", "SELECT 1", "dbo.other_procedure"})
			},
			want: []any{"SELECT 1"},
		},
		"without changes": {
			statement: statementID("shop", 7),
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(selectedRuns).WillReturnRows(sqlmock.NewRows(make([]string, 13)))
				expectChangedQueries(m, "shop", []driver.Value{7, "0xAA", "SELECT 1", ""}).WithArgs(7)
			},
			want: []any{planHistoryUnchanged},
		},
		"Query Store does not have it anymore": {
			statement: statementID("shop", 7),
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(selectedRuns).WillReturnRows(sqlmock.NewRows(make([]string, 13)))
				expectChangedQueries(m, "shop")
			},
			wantStatus:  404,
			wantMessage: "Query Store does not have this query",
		},
		"unknown database": {
			statement:   statementID("dropped", 7),
			wantStatus:  404,
			wantMessage: "Query Store does not have this query",
		},
		"closed database": {
			statement:   statementID("closed", 7),
			wantStatus:  403,
			wantMessage: missingDatabaseAccess("monitoring", planHistoryName).of("closed"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectQuery("SELECT COUNT").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
			mock.ExpectQuery("HAS_DBACCESS").WillReturnRows(databaseRows(
				databaseRow{
					name:   "closed",
					closed: true,
				},
				databaseRow{
					name: "sales",
				},
				databaseRow{
					name: "shop",
				},
			))
			if tc.prepare != nil {
				tc.prepare(mock)
			}

			response := callPlanHistory(
				t.Context(),
				db,
				FunctionsConfig{},
				"statement:"+tc.statement,
				"after:2",
				"before:6",
			)

			require.NoError(t, mock.ExpectationsWereMet())
			if tc.wantStatus != 0 {
				assert.Equal(t, tc.wantStatus, response.Status)
				assert.Contains(t, response.Message, tc.wantMessage)
				return
			}
			var got []any
			for _, row := range planHistoryRows(t, response) {
				got = append(got, row["Query"])
			}
			assert.Equal(t, tc.want, got, "without the databases that do not matter")
			assert.Equal(t, []funcapi.ParamOption{
				{
					ID:   planHistoryAllQueries,
					Name: "All queries",
				},
				{
					ID:      tc.statement,
					Name:    "SELECT 1 · shop",
					Default: true,
				},
			}, response.RequiredParams[1].Options)
		})
	}
}

// The start of a run comes from its end and a duration in microseconds: the last one for the run that ended last, the
// longest one for the run that ended first.
func TestPlanHistory_StartOfRuns(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "shop")
	at := func(seconds int64) time.Time { return time.Unix(seconds, 0) }
	expectPlanRuns(mock, "shop", planRunsRows{
		queryID: 1,
		runs: [][]driver.Value{
			// The last run started at 40 s, after the other plan ran. With the longest duration it would be 20 s.
			{"0x01", 2, 1, at(10), at(50), 30_000_000, 10_000_000, 5, 5.0, 5.0, 5.0, 5.0},
			{"0x02", 3, 1, at(39), at(39), 1_000_000, 1_000_000, 1, 1.0, 1.0, 1.0, 1.0},
			// The first run may have started at 45 s, before the plan came back. With the last duration it would be 69 s.
			{"0x02", 3, 2, at(70), at(90), 25_000_000, 1_000_000, 7, 7.0, 7.0, 7.0, 7.0},
			// The first run started at 92 s or later, after the other plan ran. So all four runs count.
			{"0x01", 2, 3, at(95), at(99), 3_000_000, 1_000_000, 4, 4.0, 4.0, 4.0, 4.0},
		},
	})
	expectChangedQueries(mock, "shop", []driver.Value{1, "0xAA", "SELECT 1", ""})

	rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{}, "after:1", "before:100"))

	require.NoError(t, mock.ExpectationsWereMet())
	type change struct{ plan, last, times, runs any }
	var got []change
	for _, row := range rows {
		got = append(got, change{row["Plan ID"], row["Last Change"], row["Changes"], row["Runs After"]})
		assert.Equal(t, planHistoryMixedNote, row["Note"])
	}
	assert.Equal(t, []change{
		{int64(2), int64(95_000), int64(2), int64(4)},
		{int64(3), int64(90_000), int64(2), int64(1)},
	}, got)
}

// The second statement can find a query gone, or fail. The changes from the other databases stay complete.
func TestPlanHistory_MissingQueryTexts(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "sales", "secret")
	expectPlanRuns(mock, "sales", changedPlan(1, 4000, 5, 2), changedPlan(2, 4000, 5, 3))
	expectChangedQueries(mock, "sales", []driver.Value{1, "0xAA", "still there", ""})
	expectPlanRuns(mock, "secret", changedPlan(1, 4000, 5, 9), changedPlan(2, 4000, 5, 9))
	mock.ExpectQuery(`FROM \[secret\].+query_store_query_text`).WillReturnError(errNoUser)

	rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{
		PlanHistory: PlanHistoryConfig{
			Limit: 2,
		},
	}, "after:2", "before:6"))

	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, rows, 2)
	assert.Equal(
		t,
		[]any{missingDatabaseAccess("monitoring", planHistoryName).of("secret"), "still there"},
		[]any{rows[0]["Query"], rows[1]["Query"]},
	)
}

func TestPlanHistory_DisappearingQuery(t *testing.T) {
	winner := changedPlan(1, 5000, 1, 5)
	replacement := changedPlan(2, 4000, 1, 4)
	text := []driver.Value{2, "0xAB", "replacement", ""}
	// Five different pairs of one query would fill both the result and its reserve.
	many := planRunsRows{queryID: 1}
	for i := range 6 {
		at := time.UnixMilli(5000 + int64(i)*100)
		duration := float64(1 + 10*i*i)
		many.runs = append(many.runs, []driver.Value{
			fmt.Sprint("shape ", i), i + 1, i + 1, at, at, 1000, 1000, 1, duration, duration, duration, duration,
		})
	}
	for name, tc := range map[string]struct {
		limit int
		shop  func(sqlmock.Sqlmock)
		want  []string
	}{
		"preserve the complete result from the previous database": {
			limit: 1,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner)
				expectChangedQueries(mock, "shop")
			},
			want: []string{"earlier database"},
		},
		"a limit from a file can exceed the schema range without overflowing the reserve": {
			limit: math.MaxInt,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner, replacement)
				expectChangedQueries(mock, "shop", text).WithArgs(1, 2)
			},
			want: []string{"replacement", "earlier database"},
		},
		"recover a local candidate below the cutoff without another scan": {
			limit: 1,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner, replacement)
				expectChangedQueries(mock, "shop")
				expectChangedQueries(mock, "shop", text)
			},
			want: []string{"replacement"},
		},
		"retained candidates need only their texts": {
			limit: 2,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner, changedPlan(2, 2500, 1, 1))
				expectChangedQueries(mock, "shop")
				expectChangedQueries(mock, "shop", text)
			},
			want: []string{"earlier database", "replacement"},
		},
		"one missing query cannot consume every replacement": {
			limit: 2,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", many, replacement, changedPlan(3, 3500, 1, 3))
				expectChangedQueries(mock, "shop").WithArgs(1)
				expectChangedQueries(mock, "shop", text, []driver.Value{3, "0xAC", "second replacement", ""}).
					WithArgs(2, 3)
			},
			want: []string{"replacement", "second replacement"},
		},
		"discard missing pairs on both sides of the cutoff": {
			limit: 2,
			shop: func(mock sqlmock.Sqlmock) {
				// The last two pairs of query 1 rank on either side of query 2
				// in both orders. The earlier pairs must be discarded first.
				expectPlanRuns(mock, "shop", many, changedPlan(2, 5450, 1, 81), changedPlan(3, 3500, 1, 3))
				expectChangedQueries(mock, "shop", text).WithArgs(1, 2)
				// Group the replacement with the surviving winner, even if they have different text IDs.
				expectChangedQueries(mock, "shop", text, []driver.Value{3, "0xAC", "next query", ""}).WithArgs(2, 3)
			},
			want: []string{"replacement", "next query"},
		},
		"cleanup removes a survivor during the replacement lookup": {
			limit: 2,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner, replacement, changedPlan(3, 3500, 1, 3))
				expectChangedQueries(mock, "shop", text).WithArgs(1, 2)
				expectChangedQueries(mock, "shop", []driver.Value{3, "0xAC", "next query", ""}).WithArgs(2, 3)
			},
			want: []string{"next query", "earlier database"},
		},
		"earlier winner outranks every remaining local row": {
			limit: 1,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner, changedPlan(2, 2500, 1, 1), changedPlan(3, 2400, 1, 1))
				expectChangedQueries(mock, "shop").WithArgs(1)
			},
			want: []string{"earlier database"},
		},
		"keep earlier results when cleanup exhausts the reserve": {
			limit: 1,
			shop: func(mock sqlmock.Sqlmock) {
				expectPlanRuns(mock, "shop", winner, replacement)
				expectChangedQueries(mock, "shop")
				expectChangedQueries(mock, "shop")
			},
			want: []string{"earlier database"},
		},
	} {
		for _, order := range []string{planHistoryExtraTime, planHistoryLastChange} {
			t.Run(name+"/"+order, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer db.Close()
				expectQueryHistoryDatabases(mock, "sales", "shop")
				expectPlanRuns(mock, "sales", changedPlan(1, 3000, 1, 2))
				expectChangedQueries(mock, "sales", []driver.Value{1, "0xAA", "earlier database", ""})
				tc.shop(mock)

				rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{
					PlanHistory: PlanHistoryConfig{Limit: tc.limit},
				}, "__sort:"+order, "after:2", "before:6"))

				require.NoError(t, mock.ExpectationsWereMet())
				require.Len(t, rows, len(tc.want))
				for i, want := range tc.want {
					assert.Equal(t, want, rows[i]["Query"])
				}
			})
		}
	}
}

// The ranking keeps only the best changes while it reads.
func TestPlanHistory_LimitOfManyQueries(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "shop")
	const limit = 501
	var queries []planRunsRows
	// Force an intermediate trim and spread the winners across the input.
	const count = 5 * limit
	byRank := make([]driver.Value, count)
	for i := range int64(count) {
		duration := i * 7 % count
		queries = append(queries, changedPlan(i+1, 4000, 1, float64(duration)))
		byRank[count-1-duration] = i + 1
	}
	expectPlanRuns(mock, "shop", queries...)
	for _, ids := range [][]driver.Value{byRank[:500], byRank[500:limit]} {
		texts := sqlmock.NewRows([]string{"query_id", "hash", "text", "procedure", "statement_id"})
		for _, id := range ids {
			texts.AddRow(id, "0xAA", fmt.Sprint("query ", id), "", id)
		}
		mock.ExpectQuery("query_store_query_text").WithArgs(ids...).WillReturnRows(texts)
	}

	rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{
		PlanHistory: PlanHistoryConfig{
			Limit: limit,
		},
	}, "after:2", "before:6"))

	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, rows, limit)
	for i, row := range rows {
		assert.Equal(t, float64(count-1-i), row["Duration After"])
		assert.Equal(t, fmt.Sprint("query ", row["Query ID"]), row["Query"])
	}
}

type planHistoryReleaseDeps struct {
	*testDeps
	release func(context.Context)
}

func (d planHistoryReleaseDeps) WithFunctionConnection(ctx context.Context, read func(Queryer, ServerInfo)) error {
	defer d.release(ctx)
	return d.testDeps.WithFunctionConnection(ctx, read)
}

// End the request at connection release, after a successful read and before the
// reader publishes the ranking. There is no text lookup for an empty window.
func TestPlanHistory_RequestEndsAfterSQL(t *testing.T) {
	for name, status := range map[string]int{"canceled": 499, "deadline": 504} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer db.Close()
				expectQueryHistoryDatabases(mock, "shop")
				expectPlanRuns(mock, "shop", changedPlan(1, 3000, 1, 2))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				deps := planHistoryReleaseDeps{
					testDeps: &testDeps{db: db},
					release: func(queryCtx context.Context) {
						if status == 499 {
							cancel()
						}
						<-queryCtx.Done()
					},
				}
				r := newRouter(deps, logger.New(), FunctionsConfig{})
				response := r.HandleRaw(ctx, funcapi.RawMethodRequest{
					Method: planHistoryMethodID,
					Args:   []string{"after:4", "before:6"},
				})

				require.NoError(t, mock.ExpectationsWereMet())
				assert.Equal(t, status, response.Status, response.Message)
			})
		})
	}
}

func TestPlanHistory_Errors(t *testing.T) {
	tests := map[string]struct {
		cfg         PlanHistoryConfig
		args        []string
		prepare     func(sqlmock.Sqlmock)
		wantStatus  int
		wantMessage string
	}{
		"turned off": {
			cfg: PlanHistoryConfig{
				Disabled: true,
			},
			wantStatus:  503,
			wantMessage: "disabled in configuration",
		},
		"invalid timeframe": {
			args:        []string{"after:yesterday"},
			wantStatus:  400,
			wantMessage: "after must be integer Unix seconds",
		},
		"invalid sort": {
			args:        []string{"__sort:Runs After"},
			wantStatus:  400,
			wantMessage: `cannot sort by "Runs After"`,
		},
		"row without a query": {
			args:        []string{"statement:" + noStatementID},
			wantStatus:  400,
			wantMessage: "this row is a message",
		},
		"Query Store is off": {
			prepare:     func(m sqlmock.Sqlmock) { expectQueryHistoryDatabases(m) },
			wantStatus:  503,
			wantMessage: "SET QUERY_STORE = ON",
		},
		"no access": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				m.ExpectQuery(`FROM \[shop\]`).WillReturnError(errNoUser)
			},
			wantStatus:  403,
			wantMessage: missingDatabaseAccess("monitoring", planHistoryName).of("shop"),
		},
		"the statement for the runs fails halfway": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				m.ExpectQuery(`FROM \[shop\]`).WillReturnRows(sqlmock.NewRows(make([]string, 13)).
					AddRow(1, "0x01", 2, 1, time.UnixMilli(0), time.UnixMilli(0), 0, 0, 1, 1.0, 1.0, 1.0, 1.0).
					RowError(0, errors.New("connection reset")))
			},
			wantStatus:  500,
			wantMessage: "connection reset",
		},
		"the statement for the texts fails halfway": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				change := time.Now().Add(-time.Minute).UnixMilli()
				expectPlanRuns(m, "shop", changedPlan(1, change, 5, 2), changedPlan(2, change, 5, 2))
				m.ExpectQuery("query_store_query_text").WillReturnRows(sqlmock.NewRows(make([]string, 5)).
					AddRow(1, "0xAA", "SELECT 1", "", 1).
					AddRow(2, "0xAB", "SELECT 2", "", 2).
					RowError(1, errors.New("connection reset")))
			},
			wantStatus:  500,
			wantMessage: "connection reset",
		},
		"timeout": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				m.ExpectQuery(`FROM \[shop\]`).WillReturnError(context.DeadlineExceeded)
			},
			wantStatus:  504,
			wantMessage: "functions.plan_history.timeout",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			require.NoError(t, err)
			defer db.Close()
			if tc.prepare != nil {
				tc.prepare(mock)
			}

			response := callPlanHistory(t.Context(), db, FunctionsConfig{
				PlanHistory: tc.cfg,
			}, tc.args...)

			assert.Equal(t, tc.wantStatus, response.Status)
			assert.Contains(t, response.Message, tc.wantMessage)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
