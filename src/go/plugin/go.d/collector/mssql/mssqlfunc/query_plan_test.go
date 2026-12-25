// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/showplan"
)

const (
	testPlanStatement = "SELECT id, name FROM dbo.customers WHERE email = @email"
	testPlanQuery     = "(@email nvarchar(100))" + testPlanStatement
)

func testPlanXML(t *testing.T) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join("internal", "showplan", "testdata", "find_customer.xml"))
	require.NoError(t, err)
	return string(text)
}

func callQueryPlan(
	ctx context.Context,
	db Queryer,
	cfg QueryPlanConfig,
	statement, plan string,
) *funcapi.FunctionResponse {
	selections := make(map[string][]string)
	if statement != "" {
		selections[paramStatement] = []string{statement}
	}
	if plan != "" {
		selections[paramPlan] = []string{plan}
	}
	payload, _ := json.Marshal(map[string]any{
		"selections": selections,
	})
	return newRouter(&testDeps{
		db: db,
	}, logger.New(), FunctionsConfig{
		QueryPlan: cfg,
	}).HandleRaw(ctx, funcapi.RawMethodRequest{
		Method:  queryPlanMethodID,
		Payload: payload,
	})
}

func expectListedStatements(mock sqlmock.Sqlmock, database string, rows ...[]any) {
	listed := sqlmock.NewRows([]string{"query_id", "text", "runs", "duration"})
	for _, row := range rows {
		listed.AddRow(row[0], row[1], row[2], row[3])
	}
	mock.ExpectQuery(`SELECT TOP 200 MIN\(q.query_id\).+FROM \[` + database + `\]`).WillReturnRows(listed)
}

// expectStatement prepares a query with two plan shapes. The first one has plan IDs 4 and 9.
func expectStatement(mock sqlmock.Sqlmock, queryID int64) {
	expectStatementText(mock, queryID, testPlanQuery)
}

func expectStatementText(mock sqlmock.Sqlmock, queryID int64, query string) {
	mock.ExpectQuery(`PLAN PER VALUE.+FROM \[shop\].+WHERE q.query_id = @query`).
		WithArgs(sql.Named("query", queryID)).
		WillReturnRows(sqlmock.NewRows([]string{"text", "hash", "variant", "procedure"}).
			AddRow(query, "0xAA", 0, "dbo.find_customer"))
	at := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(`FROM \[shop\]\.sys\.query_store_plan.+t.query_sql_text = one_text.query_sql_text`).
		WithArgs(sql.Named("query", queryID)).
		WillReturnRows(sqlmock.NewRows([]string{
			"query_id", "plan_id", "shape", "forced", "failures", "reason", "compiled",
			"runs", "duration", "cpu", "reads", "row_count", "first_run", "last_run",
		}).
			AddRow(71, 9, "0x01", 0, 0, "", at.Add(2*time.Hour), 0, 0.0, 0.0, 0.0, 0.0, nil, nil).
			AddRow(71, 5, "0x02", 1, 1, "NO_INDEX", at, 1, 20.0, 10.0, 50.0, 1.0, at, at).
			AddRow(70, 4, "0x01", 1, 2, "NO_PLAN", at, 3, 60.0, 30.0, 300.0, 3.0, at, at.Add(time.Hour)))
}

func expectPlanText(mock sqlmock.Sqlmock, planID int64, text any) {
	mock.ExpectQuery(`SELECT query_plan FROM \[shop\]\.sys\.query_store_plan WHERE plan_id = @plan`).
		WithArgs(sql.Named("plan", planID)).
		WillReturnRows(sqlmock.NewRows([]string{"query_plan"}).AddRow(text))
}

func planOptionNames(param funcapi.ParamConfig) (ids []string, selected string) {
	for _, option := range param.Options {
		ids = append(ids, option.ID)
		if option.Default {
			selected = option.ID
		}
	}
	return ids, selected
}

func TestQueryPlanReader_GroupsPlans(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	at := func(minute int) time.Time { return time.Date(2026, 1, 1, 10, minute, 0, 0, time.UTC) }

	// The highest ID in a shape has no runs. Other shapes tie on duration.
	mock.ExpectQuery("FROM .*query_store_plan").WithArgs(sql.Named("query", int64(70))).
		WillReturnRows(sqlmock.NewRows([]string{
			"query_id", "plan_id", "shape", "forced", "failures", "reason", "compiled",
			"runs", "duration", "cpu", "reads", "row_count", "first_run", "last_run",
		}).
			AddRow(72, 9, "0x01", 1, 2, "NO_INDEX", at(5), 0, 0, 0, 0, 0, nil, nil).
			AddRow(70, 3, "0x02", 0, 0, "", at(1), 1, 50, 0, 0, 0, at(2), at(2)).
			AddRow(71, 4, "0x01", 0, 0, "", at(2), 2, 30, 20, 8, 6, at(3), at(4)).
			AddRow(70, 5, "0x03", 0, 0, "", at(3), 1, 50, 0, 0, 0, at(4), at(4)).
			AddRow(70, 7, "0x01", 0, 0, "", at(4), 1, 40, 10, 1, 1, at(1), at(9)).
			AddRow(71, 6, "0x04", 0, 0, "", at(4), 0, 0, 0, 0, 0, nil, nil))

	reader := queryPlanReader{&queryStoreReader{
		store: &queryStore{
			deps: &testDeps{
				db: db,
			},
		},
	}}
	stmt := plannedStatement{
		queryStoreStatement: queryStoreStatement{
			database: "shop",
			queryID:  70,
		},
	}
	require.NoError(t, reader.readPlans(t.Context(), queryStoreDatabase{
		name:   "shop",
		prefix: "[shop].",
	}, &stmt))
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, []int64{70, 71, 72}, stmt.queryIDs)
	require.Len(t, stmt.plans, 4)
	shape := stmt.plans[0]
	assert.Equal(t, "0x01", shape.hash)
	assert.Equal(t, []storedPlan{
		{id: 4, queryID: 71, compiled: at(2)},
		{id: 7, queryID: 70, compiled: at(4)},
		{id: 9, queryID: 72, compiled: at(5), forced: true, forceFailures: 2, forceReason: "NO_INDEX"},
	}, shape.plans)
	assert.Equal(t, planRuntime{
		planTotals: planTotals{
			runs:     3,
			duration: 70,
			cpu:      30,
			reads:    9,
			rows:     7,
		},
		first: at(1),
		last:  at(9),
	}, shape.planRuntime)
	options := planOptions(stmt.plans, 0)
	ids, _ := planOptionNames(funcapi.ParamConfig{
		Options: options,
	})
	assert.Equal(t, []string{"auto", "9", "5", "3", "6"}, ids)
	assert.Equal(
		t,
		"41% of time · 23.33 ms mean · 3 runs · 2026-01-01 10:01 to 10:09 UTC · plan 9 · forced",
		options[1].Name,
	)
	assert.Equal(t, "no recorded runs · plan 6", options[4].Name)
}

func TestQueryPlan_ShowsTheFirstQueryByDefault(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	expectQueryHistoryDatabases(mock, "sales", "secret", "shop")
	expectListedStatements(mock, "sales", []any{5, "SELECT 5", 1, 10.0})
	mock.ExpectQuery(`FROM \[secret\]`).WillReturnError(errNoUser)
	expectListedStatements(mock, "shop", []any{70, testPlanQuery, 4, 80.0}, []any{6, "SELECT\n  6", 1, 10.0})
	expectStatement(mock, 70)
	expectPlanText(mock, 9, testPlanXML(t))

	response := callQueryPlan(t.Context(), db, QueryPlanConfig{}, "", "")

	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())
	statements, selected := planOptionNames(response.RequiredParams[0])
	assert.Equal(t, []string{statementID("shop", 70), statementID("sales", 5), statementID("shop", 6)}, statements)
	assert.Equal(t, statementID("shop", 70), selected)
	assert.Equal(t, testPlanStatement+" · 80% of time · 20.00 ms mean · shop", response.RequiredParams[0].Options[0].Name)
	assert.Equal(t, "SELECT 6 · 10% of time · 10.00 ms mean · shop", response.RequiredParams[0].Options[2].Name)
	plans, selected := planOptionNames(response.RequiredParams[1])
	assert.Equal(t, []string{"auto", "9", "5"}, plans)
	assert.Equal(t, "auto", selected)

	for _, want := range []string{
		"Query: " + testPlanQuery,
		"3 runs with this plan (2026-01-01 10:00 to 11:00 UTC). Averages per run: 20.00 ms duration, 10.00 ms CPU, 100 logical reads, 1 rows.",
		"This plan has 75% of the total time of the query, which has 2 plans.",
		"Database shop, procedure dbo.find_customer (query ID 70), query IDs 70, 71, query hash 0xAA, plan IDs 4, 9 (this is plan 9 for query ID 71), plan hash 0x01.",
		missingDatabaseAccess("monitoring", queryPlanName).of("secret"),
		"functions.query_plan.show_values",
	} {
		assert.Contains(t, response.Help, want)
	}
	assert.NotContains(t, response.Help, "forced plan")
	assert.NotContains(t, response.Help, "NO_PLAN")
	assert.Contains(t, response.Help, "First compiled 2026-01-01 12:00 UTC")
	assert.NotContains(t, response.RequiredParams[1].Options[1].Name, "forced")

	columns := make([]string, len(queryPlanColumns))
	for name, column := range response.Columns {
		columns[column.(map[string]any)["index"].(int)] = name
	}
	require.Equal(t, []string{
		"Order", "Operator", "Cost %", "Object", "Index", "Conditions", "Est. Rows", "Warnings",
		"Est. Executions", "Self Cost", "Est. Total Cost", "Details", "Depth", "Parent",
	}, columns)
	rows := response.Data.([][]any)
	require.Len(t, rows, 4)
	assert.Equal(t, []any{1, "SELECT", nil, "", "", "", nil, "Type conversion can prevent an index seek"}, rows[0][:8])
	assert.Equal(t, []any{0, nil}, rows[0][12:])
	assert.Equal(t, []any{3, "Index Scan"}, rows[2][:2])
	assert.InDelta(t, 85.6, rows[2][2], 0.1)
	assert.Equal(t, []any{
		"dbo.customers",
		"ix_customers_email",
		"Filter: CONVERT_IMPLICIT(nvarchar(100),customers.email,0) = @email",
		1.0,
		"",
	}, rows[2][3:8])
	assert.Equal(t, []any{2, 2}, rows[2][12:])
}

// A row of another Function names the query and the plan by any of their IDs.
func TestQueryPlan_ShowsTheRequestedPlan(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	tests := map[string]struct {
		listed         []any
		wantStatements []string
	}{
		"in the list under another ID": {
			listed:         []any{70, testPlanQuery, 4, 80.0},
			wantStatements: []string{statementID("shop", 71)},
		},
		"not in the list": {
			listed:         []any{6, "SELECT 6", 1, 100.0},
			wantStatements: []string{statementID("shop", 6), statementID("shop", 71)},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			expectQueryHistoryDatabases(mock, "shop")
			expectStatement(mock, 71)
			expectPlanText(mock, 4, testPlanXML(t)) // Plan 9 has the same operators, but can have other values.
			expectListedStatements(mock, "shop", tc.listed)

			response := callQueryPlan(t.Context(), db, QueryPlanConfig{}, statementID("shop", 71), "4")

			require.Equal(t, 200, response.Status, response.Message)
			require.NoError(t, mock.ExpectationsWereMet())
			statements, selected := planOptionNames(response.RequiredParams[0])
			assert.Equal(t, tc.wantStatements, statements)
			assert.Equal(t, statementID("shop", 71), selected)
			plans, selected := planOptionNames(response.RequiredParams[1])
			assert.Equal(t, []string{"auto", "4", "5"}, plans)
			assert.Equal(t, "4", selected)
			assert.Contains(t, response.RequiredParams[1].Options[1].Name, "plan 4 · forced")
			assert.Contains(t, response.Help, "First compiled 2026-01-01 10:00 UTC")
			assert.Contains(t, response.Help, "2 times, last because of NO_PLAN")
			assert.Contains(t, response.Help, "plan IDs 4, 9 (this is plan 4 for query ID 70)")
		})
	}
}

func TestQueryPlan_KeepsThePlanWithoutTheList(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "shop")
	expectStatement(mock, 70)
	expectPlanText(mock, 5, testPlanXML(t))
	mock.ExpectQuery("SELECT TOP 200").WillReturnError(context.DeadlineExceeded)

	response := callQueryPlan(t.Context(), db, QueryPlanConfig{}, statementID("shop", 70), "5")

	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Len(t, response.Data, 4)
	assert.Len(t, response.RequiredParams[0].Options, 1)
	assert.Contains(t, response.Help, "It failed to do so 1 time, last because of NO_INDEX, and used another plan.")
}

func TestQueryPlan_ShowsValuesOnlyWhenTurnedOn(t *testing.T) {
	const value = "user99@example.com"

	for name, show := range map[string]bool{"default": false, "turned on": true} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			require.NoError(t, err)
			defer db.Close()
			expectQueryHistoryDatabases(mock, "shop")
			expectStatement(mock, 70)
			expectPlanText(mock, 9, strings.ReplaceAll(testPlanXML(t), "=[@email]", "=N&apos;"+value+"&apos;"))
			expectListedStatements(mock, "shop")

			response := callQueryPlan(t.Context(), db, QueryPlanConfig{
				ShowValues: show,
			}, statementID("shop", 70), "")

			require.Equal(t, 200, response.Status, response.Message)
			raw, err := json.Marshal(response)
			require.NoError(t, err)
			assert.Equal(t, show, strings.Contains(string(raw), value))
			assert.Equal(
				t,
				show,
				strings.Contains(response.Help, "SQL Server first compiled this plan for @email = N'"+value+"'."),
			)
		})
	}
}

func TestQueryPlan_MasksStoredConstants(t *testing.T) {
	const query = "SELECT a - 7 FROM t WHERE b = -8 AND c = 'pending' AND d = @p OPTION (RECOMPILE)"
	const xml = `<ShowPlanXML><BatchSequence><Batch><Statements><StmtSimple StatementType="SELECT"><QueryPlan>
<RelOp PhysicalOp="Filter"><Filter><Predicate>
<ScalarOperator ScalarString="[a]=(-7) OR [b]=(8) OR [c]=N'pending 00:00:00' OR [d]=(-8)">
<Const ConstValue="(-7)"/><Const ConstValue="(8)"/><Const ConstValue="N'pending 00:00:00'"/><Const ConstValue="(-8)"/>
</ScalarOperator></Predicate></Filter></RelOp></QueryPlan></StmtSimple></Statements></Batch></BatchSequence></ShowPlanXML>`
	for show, want := range map[bool]string{
		false: "Filter: a = ? OR b = ? OR c = ? OR d = -8",
		true:  "Filter: a = -7 OR b = 8 OR c = N'pending 00:00:00' OR d = -8",
	} {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		expectQueryHistoryDatabases(mock, "shop")
		expectStatementText(mock, 70, query)
		expectPlanText(mock, 9, xml)
		expectListedStatements(mock, "shop")
		response := callQueryPlan(t.Context(), db, QueryPlanConfig{
			ShowValues: show,
		}, statementID("shop", 70), "")
		rows := planHistoryRows(t, response)
		require.NoError(t, mock.ExpectationsWereMet())
		require.Len(t, rows, 2)
		assert.Equal(t, want, rows[1]["Conditions"])
	}
}

func TestQueryPlan_WithoutUsableText(t *testing.T) {
	for name, tc := range map[string]struct {
		text any
		want string
	}{
		"no text":    {text: nil, want: "Query Store has no operators for this plan"},
		"unreadable": {text: "<ShowPlanXML>", want: "Netdata cannot read this plan"},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			require.NoError(t, err)
			defer db.Close()
			expectQueryHistoryDatabases(mock, "shop")
			expectStatement(mock, 70)
			expectPlanText(mock, 9, tc.text)
			expectListedStatements(mock, "shop")

			response := callQueryPlan(t.Context(), db, QueryPlanConfig{}, statementID("shop", 70), "auto")

			require.Equal(t, 200, response.Status, response.Message)
			rows := response.Data.([][]any)
			require.Len(t, rows, 1)
			assert.Equal(t, tc.want, rows[0][1])
			assert.Contains(t, response.Help, "3 runs with this plan")
		})
	}
}

func TestQueryPlan_Info(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "shop")
	expectListedStatements(mock, "shop", []any{70, testPlanQuery, 4, 80.0})

	response := newTestRouter(db).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: queryPlanMethodID,
		Info:   true,
	})

	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, mock.ExpectationsWereMet())
	statements, _ := planOptionNames(response.RequiredParams[0])
	assert.Equal(t, []string{statementID("shop", 70)}, statements)
	plans, _ := planOptionNames(response.RequiredParams[1])
	assert.Equal(t, []string{"auto"}, plans)
}

func TestQueryPlan_Errors(t *testing.T) {
	statement := statementID("shop", 70)
	tests := map[string]struct {
		cfg         QueryPlanConfig
		statement   string
		plan        string
		prepare     func(sqlmock.Sqlmock)
		wantStatus  int
		wantMessage string
	}{
		"turned off": {
			cfg: QueryPlanConfig{
				Disabled: true,
			},
			wantStatus:  503,
			wantMessage: "disabled in configuration",
		},
		"invalid query": {
			statement:   "70",
			wantStatus:  400,
			wantMessage: "statement is not one of the listed queries",
		},
		"row that names databases without data": {
			statement:   noStatementID,
			wantStatus:  400,
			wantMessage: "this row is a message",
		},
		"invalid plan": {
			statement:   statement,
			plan:        "0x01",
			wantStatus:  400,
			wantMessage: "plan must be auto or a plan ID",
		},
		"nothing recorded": {
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				expectListedStatements(m, "shop")
			},
			wantStatus:  503,
			wantMessage: "has not recorded any query yet",
		},
		"query is gone": {
			statement: statement,
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				m.ExpectQuery("PLAN PER VALUE").
					WillReturnRows(sqlmock.NewRows([]string{"text", "hash", "variant", "procedure"}))
			},
			wantStatus:  404,
			wantMessage: "does not have this query",
		},
		"database is gone": {
			statement: statement,
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "sales")
			},
			wantStatus:  404,
			wantMessage: "does not have this query",
		},
		"Query Store of the database is off": {
			statement: statement,
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryStoreDatabases(m, []string{"sales"}, []string{"shop"})
			},
			wantStatus:  503,
			wantMessage: "Query Store is off: shop",
		},
		"plan of another query": {
			statement: statement,
			plan:      "6",
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				expectStatement(m, 70)
			},
			wantStatus:  404,
			wantMessage: "does not have this plan",
		},
		"no access to the database": {
			statement: statement,
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "sales", "shop")
				m.ExpectQuery("PLAN PER VALUE").WillReturnError(errNoUser)
			},
			wantStatus:  403,
			wantMessage: missingDatabaseAccess("monitoring", queryPlanName).of("shop"),
		},
		"timeout": {
			statement: statement,
			prepare: func(m sqlmock.Sqlmock) {
				expectQueryHistoryDatabases(m, "shop")
				m.ExpectQuery("PLAN PER VALUE").WillReturnError(context.DeadlineExceeded)
			},
			wantStatus:  504,
			wantMessage: "functions.query_plan.timeout",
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

			response := callQueryPlan(t.Context(), db, tc.cfg, tc.statement, tc.plan)

			assert.Equal(t, tc.wantStatus, response.Status)
			assert.Contains(t, response.Message, tc.wantMessage)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQueryStoreReader_NamesDatabasesWithoutQueryStore(t *testing.T) {
	var many []string
	for i := range 23 {
		many = append(many, fmt.Sprintf("db%02d", i))
	}
	for name, tc := range map[string]struct {
		off  []string
		want string
	}{
		"none": {},
		"some": {
			off:  []string{"archive", "sales"},
			want: "No data from databases where Query Store is off: archive, sales.",
		},
		"many": {
			off:  many,
			want: "No data from databases where Query Store is off: " + strings.Join(many[:20], ", ") + " and 3 more.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
			require.NoError(t, err)
			defer db.Close()
			expectQueryStoreDatabases(mock, []string{"shop"}, tc.off)
			expectPlanRuns(mock, "shop")

			response := callPlanHistory(t.Context(), db, FunctionsConfig{})

			require.Equal(t, 200, response.Status, response.Message)
			assert.Equal(t, strings.TrimSpace(planHistoryHelp+"\n\n"+tc.want), response.Help)
			assert.Empty(t, response.Data)
		})
	}
}

func TestQueryPlanData_LargePlan(t *testing.T) {
	plan, err := showplan.Parse(testPlanXML(t), showplan.Options{})
	require.NoError(t, err)

	rows := queryPlanData(plan, 1)

	require.Len(t, rows, 4)
	assert.Equal(t, []any{1, 2, 3, 5}, []any{rows[0][0], rows[1][0], rows[2][0], rows[3][0]})
	assert.Equal(t, "1 operator is not shown", rows[3][1])
	assert.Equal(t, 1, rows[3][len(rows[3])-1])
}
