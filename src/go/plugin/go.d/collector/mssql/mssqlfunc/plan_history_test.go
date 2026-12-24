// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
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

var planHistorySQLColumns = []string{
	"query_id", "hash", "text", "procedure", "changes", "last_change", "extra", "mixed",
	"old_shape", "old_plan_id", "old_runs", "old_duration", "old_cpu", "old_reads", "old_rows",
	"shape", "plan_id", "runs", "duration", "cpu", "reads", "row_count",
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

func TestPlanHistory(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	expectQueryHistoryDatabases(mock, "sales", "secret", "shop")
	args := []any{sql.Named("after", time.Unix(1_749_990_000, 0)), sql.Named("before", time.Unix(1_749_993_600, 0))}
	mock.ExpectQuery(`SELECT TOP 2 .+FROM \[sales\].+ORDER BY extra DESC`).
		WithArgs(args[0], args[1]).
		WillReturnRows(sqlmock.NewRows(planHistorySQLColumns).
			AddRow(1, "0xAA", "SELECT 1", "", 1, 1000, 5.0, false, "0x01", 2, 1, 1.0, 1.0, 1.0, 1.0, "0x02", 3, 5, 2.0, 2.0, 2.0, 2.0).
			AddRow(2, "0xAB", "SELECT 2", "", 1, 1000, -5.0, false, "0x01", 4, 1, 1.0, 1.0, 1.0, 1.0, "0x02", 5, 5, 0.0, 0.0, 0.0, 0.0),
		)
	mock.ExpectQuery(`FROM \[secret\]`).WillReturnError(errNoUser)
	mock.ExpectQuery(`FROM \[shop\]`).
		WillReturnRows(sqlmock.NewRows(planHistorySQLColumns).
			AddRow(
				70, "0xAC", testPlanQuery, "dbo.find_customer", 2, 2000, 90.0, false,
				"0x03", 4, 100, 1.5, 1.0, 10.0, 3.0, "0x04", 5, 10, 10.5, 9.0, 800.0, 30.0,
			))
	mock.ExpectQuery(`query_plan.+FROM \[shop\].+IN \(@p1,@p2\)`).WithArgs(4, 5).
		WillReturnRows(sqlmock.NewRows([]string{"plan_id", "query_plan"}).AddRow(4, "").AddRow(5, testPlanXML(t)))
	mock.ExpectQuery(`query_plan.+FROM \[sales\].+IN \(@p1,@p2\)`).WithArgs(2, 3).WillReturnError(errReplica)

	response := callPlanHistory(t.Context(), db, FunctionsConfig{
		PlanHistory: PlanHistoryConfig{
			Limit: 2,
		},
	}, "after:1749990000", "before:1749993600")

	rows := planHistoryRows(t, response)
	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, rows, 3)
	assert.Equal(t, missingPermission+": secret", rows[0]["Query"])
	assert.Equal(t, map[string]any{"severity": "warning"}, rows[0][rowOptionsColumn])
	assert.Equal(t, noStatementID, rows[0][statementIDColumn])
	assert.Equal(t, map[string]any{
		"Last Change":             int64(2000),
		"Query":                   testPlanQuery,
		"Database":                "shop",
		"Procedure":               "dbo.find_customer",
		"Extra Time":              90.0,
		"Avg Duration Before":     1.5,
		"Avg Duration After":      10.5,
		"Avg CPU Before":          1.0,
		"Avg CPU After":           9.0,
		"Avg Reads Before":        10.0,
		"Avg Reads After":         800.0,
		"Avg Rows Before":         3.0,
		"Avg Rows After":          30.0,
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
		"Previous Plan":           nil,
		"Plan":                    rows[1]["Plan"],
		rowOptionsColumn:          map[string]any{"severity": "normal"},
		rowIDColumn:               "change:shop:70:0x03:0x04",
		statementIDColumn:         statementID("shop", 70),
		planIDColumn:              "5",
		planHistoryPreviousPlanID: "4",
	}, rows[1])
	assert.Contains(t, rows[1]["Plan"], "Index Scan on dbo.customers (ix_customers_email)")
	assert.Equal(t, "SELECT 1", rows[2]["Query"])
	assert.Nil(t, rows[2]["Plan"], "the plans of this database could not be read")
	assert.Equal(t, "Previous Plan", response.Columns["Plan"].(map[string]any)["compare_with"])
	assert.Len(t, response.RowLinks, 2)
}

// The runs of a plan that came back within an interval are not counted. Without them there is nothing to rank by.
func TestPlanHistory_RowsWithoutAveragesComeLast(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "sales", "shop")
	mock.ExpectQuery(`FROM \[sales\]`).WillReturnRows(sqlmock.NewRows(planHistorySQLColumns).AddRow(
		1, "0xAA", "came back", "", 1, 1000, nil, true,
		"0x01", 2, 0, nil, nil, nil, nil, "0x02", 3, 5, 2.0, 2.0, 2.0, 2.0,
	))
	mock.ExpectQuery(`FROM \[shop\]`).WillReturnRows(sqlmock.NewRows(planHistorySQLColumns).AddRow(
		1, "0xAA", "faster", "", 1, 1000, -5.0, false,
		"0x01", 2, 1, 3.0, 1.0, 1.0, 1.0, "0x02", 3, 5, 2.0, 2.0, 2.0, 2.0,
	))
	mock.ExpectQuery("query_plan").WillReturnError(context.DeadlineExceeded)
	mock.ExpectQuery("query_plan").WillReturnError(context.DeadlineExceeded)

	rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{}))

	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, rows, 2)
	assert.Equal(t, []any{"faster", "came back"}, []any{rows[0]["Query"], rows[1]["Query"]})
	assert.Nil(t, rows[0]["Note"])
	assert.Equal(t, planHistoryMixedNote, rows[1]["Note"])
	assert.Equal(t, int64(0), rows[1]["Runs Before"])
	for _, column := range []string{"Extra Time", "Avg Duration Before", "Avg CPU Before", "Avg Reads Before", "Avg Rows Before"} {
		assert.Nil(t, rows[1][column], column)
	}
	assert.Equal(t, 2.0, rows[1]["Avg Duration After"])
}

// A database that fails loses only its own comparisons, also when the changes do not fit into one batch.
func TestPlanHistoryReader_AddTexts_ContinuesWithoutAFailedDatabase(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	sales, shop := queryStoreDatabase{
		name:   "sales",
		prefix: "[sales].",
	}, queryStoreDatabase{
		name:   "shop",
		prefix: "[shop].",
	}
	var changes []planChange
	for i := range int64(planHistoryTextBatch) + 2 {
		c := planChange{
			database: shop,
		}
		if i%planHistoryTextBatch == 0 {
			c.database = sales
		}
		c.old.planID, c.new.planID = 2*i+1, 2*i+2
		changes = append(changes, c)
	}
	mock.ExpectQuery(`FROM \[sales\]`).WillReturnError(errReplica)
	for _, batch := range [][]planChange{changes[1:planHistoryTextBatch], changes[planHistoryTextBatch+1:]} {
		plans := sqlmock.NewRows([]string{"plan_id", "query_plan"})
		for _, c := range batch {
			plans.AddRow(c.old.planID, testPlanXML(t)).AddRow(c.new.planID, testPlanXML(t))
		}
		mock.ExpectQuery(`FROM \[shop\]`).WillReturnRows(plans)
	}
	reader := planHistoryReader{
		queryStoreReader: &queryStoreReader{
			store: &queryStore{
				deps: &testDeps{
					db: db,
				},
			},
			databases: []queryStoreDatabase{sales, shop},
		},
	}

	err = reader.addTexts(t.Context(), changes)

	require.ErrorContains(t, err, "database sales")
	require.NoError(t, mock.ExpectationsWereMet())
	for i, c := range changes {
		assert.Equal(t, c.database == shop, c.old.text != "" && c.new.text != "", "change %d", i)
	}
}

// When the size is used up, the changes that rank first have their comparison, whatever database they are from.
func TestPlanHistoryReader_AddTexts_KeepsTheRanking(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	first, second := queryStoreDatabase{
		name:   "sales",
		prefix: "[sales].",
	}, queryStoreDatabase{
		name:   "shop",
		prefix: "[shop].",
	}
	scan := `<RelOp PhysicalOp="Table Scan" LogicalOp="Table Scan"><TableScan><Object Table="[` + strings.Repeat(
		"t",
		4000,
	) + `]"/>`
	large := `<ShowPlanXML><BatchSequence><Batch><Statements><StmtSimple StatementType="SELECT"><QueryPlan>` +
		`<RelOp PhysicalOp="Concatenation" LogicalOp="Concatenation"><Concat>` +
		strings.Repeat(scan+`</TableScan></RelOp>`, 200) +
		`</Concat></RelOp></QueryPlan></StmtSimple></Statements></Batch></BatchSequence></ShowPlanXML>`
	changes := make([]planChange, 2) // Each has two plans with 0.8 MB of text, and 2 MB is the limit.
	changes[0].database, changes[0].old.planID, changes[0].new.planID = second, 1, 2
	changes[1].database, changes[1].old.planID, changes[1].new.planID = first, 3, 4
	mock.ExpectQuery(`FROM \[shop\]`).
		WillReturnRows(sqlmock.NewRows([]string{"plan_id", "query_plan"}).AddRow(1, large).AddRow(2, large))
	mock.ExpectQuery(`FROM \[sales\]`).
		WillReturnRows(sqlmock.NewRows([]string{"plan_id", "query_plan"}).AddRow(3, large).AddRow(4, large))
	reader := planHistoryReader{
		queryStoreReader: &queryStoreReader{
			store: &queryStore{
				deps: &testDeps{
					db: db,
				},
			},
			databases: []queryStoreDatabase{first, second},
		},
	}

	require.ErrorContains(t, reader.addTexts(t.Context(), changes), "too large")
	require.NoError(t, mock.ExpectationsWereMet())

	assert.NotEmpty(t, changes[0].new.text)
	assert.Empty(t, changes[1].new.text)
}

// Query Plan and the comparison in Plan History must make the same conservative decision on stored constants.
func TestPlanValuesInBothFunctions(t *testing.T) {
	const query = "SELECT a - 7 FROM t WHERE b = -8 AND c = 'pending' AND d = @p OPTION (RECOMPILE)"
	const xml = `<ShowPlanXML><BatchSequence><Batch><Statements><StmtSimple StatementType="SELECT"><QueryPlan>
<RelOp PhysicalOp="Filter"><Filter><Predicate>
<ScalarOperator ScalarString="[a]=(-7) OR [b]=(8) OR [c]=N'pending 00:00:00' OR [d]=(-8)">
<Const ConstValue="(-7)"/><Const ConstValue="(8)"/><Const ConstValue="N'pending 00:00:00'"/><Const ConstValue="(-8)"/>
</ScalarOperator></Predicate></Filter></RelOp></QueryPlan></StmtSimple></Statements></Batch></BatchSequence></ShowPlanXML>`
	const masked = "a = ? OR b = ? OR c = ? OR d = -8"
	f := funcQueryPlan{router: &router{}}
	plan, _ := f.parse(&plannedStatement{text: query}, xml)
	assert.Contains(t, plan.Text(100), masked)
	f.router.cfg.QueryPlan.ShowValues = true
	plan, _ = f.parse(&plannedStatement{text: query}, xml)
	assert.Contains(t, plan.Text(100), "a = -7 OR b = 8 OR c = N'pending 00:00:00' OR d = -8")

	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("query_store_plan").WithArgs(1, 2).WillReturnRows(
		sqlmock.NewRows([]string{"plan_id", "query_plan"}).AddRow(1, xml).AddRow(2, xml))
	shop := queryStoreDatabase{name: "shop", prefix: "[shop]."}
	changes := []planChange{{database: shop, query: query, old: planUse{planID: 1}, new: planUse{planID: 2}}}
	reader := planHistoryReader{&queryStoreReader{
		store:     &queryStore{deps: &testDeps{db: db}},
		databases: []queryStoreDatabase{shop},
	}}
	require.NoError(t, reader.addTexts(t.Context(), changes))
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Contains(t, changes[0].old.text, masked)
	assert.Contains(t, changes[0].new.text, masked)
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
			mock.ExpectQuery("ORDER BY extra DESC").WillReturnRows(sqlmock.NewRows(planHistorySQLColumns).
				AddRow(70, "0xAA", query, "", 1, 1000, 5.0, false,
					"0x01", 2, 1, 1.0, 1.0, 1.0, 1.0, "0x02", 3, 5, 2.0, 2.0, 2.0, 2.0))
			mock.ExpectQuery("query_plan").WillReturnRows(sqlmock.NewRows([]string{"plan_id", "query_plan"}).
				AddRow(2, xml).AddRow(3, xml))
			rows := planHistoryRows(t, callPlanHistory(t.Context(), db, FunctionsConfig{}))
			require.NoError(t, mock.ExpectationsWereMet())
			require.Len(t, rows, 1)
			assert.Equal(t, visible, rows[0]["Query"])
			for _, column := range []string{"Previous Plan", "Plan"} {
				assert.Contains(t, rows[0][column], "customers.email,0) = "+tc.want)
			}
		})
	}
}

func TestPlanHistoryReader_AddTexts_PreservesCompletedComparisons(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	sales := queryStoreDatabase{name: "sales", prefix: "[sales]."}
	shop := queryStoreDatabase{name: "shop", prefix: "[shop]."}
	changes := []planChange{
		{database: shop, old: planUse{planID: 9}, new: planUse{planID: 8}},
		{database: shop, old: planUse{planID: 8}, new: planUse{planID: 1}},
		{database: shop, old: planUse{planID: 8}, new: planUse{planID: 9}},
		{database: sales, old: planUse{planID: 2}, new: planUse{planID: 3}},
	}
	xml := testPlanXML(t)
	mock.ExpectQuery(`FROM \[shop\].+ORDER BY`).WithArgs(9, 8, 1).
		WillReturnRows(sqlmock.NewRows([]string{"plan_id", "query_plan"}).
			AddRow(9, xml).AddRow(8, xml).AddRow(1, xml).RowError(2, errReplica))
	mock.ExpectQuery(`FROM \[sales\]`).WillReturnRows(sqlmock.NewRows([]string{"plan_id", "query_plan"}).
		AddRow(2, xml).AddRow(3, xml))
	reader := planHistoryReader{&queryStoreReader{
		store:     &queryStore{deps: &testDeps{db: db}},
		databases: []queryStoreDatabase{sales, shop},
	}}

	require.ErrorContains(t, reader.addTexts(t.Context(), changes), errReplica.Error())
	require.NoError(t, mock.ExpectationsWereMet())
	assert.NotEmpty(t, changes[0].old.text)
	assert.NotEmpty(t, changes[0].new.text)
	assert.Empty(t, changes[1].old.text)
	assert.Empty(t, changes[1].new.text)
	assert.NotEmpty(t, changes[2].old.text)
	assert.NotEmpty(t, changes[2].new.text)
	assert.NotEmpty(t, changes[3].new.text)
}

func TestPlanHistory_SortByLastChange(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()
	expectQueryHistoryDatabases(mock, "sales", "shop")
	for i, name := range []string{"sales", "shop"} {
		mock.ExpectQuery(`FROM \[` + name + `\].+ORDER BY last_change DESC`).
			WillReturnRows(sqlmock.NewRows(planHistorySQLColumns).AddRow(
				1, "0xAA", name, "", 1, 1000+i, 5.0-float64(i), false,
				"0x01", 2, 1, 1.0, 1.0, 1.0, 1.0, "0x02", 3, 5, 2.0, 2.0, 2.0, 2.0,
			))
	}
	mock.ExpectQuery("query_plan").WillReturnError(context.DeadlineExceeded)
	mock.ExpectQuery("query_plan").WillReturnError(context.DeadlineExceeded)

	response := callPlanHistory(t.Context(), db, FunctionsConfig{
		QueryPlan: QueryPlanConfig{
			Disabled: true,
		},
	}, "__sort:Last Change")

	rows := planHistoryRows(t, response)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, []any{"shop", "sales"}, []any{rows[0]["Query"], rows[1]["Query"]})
	assert.Empty(t, response.RowLinks, "Query Plan is turned off")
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
			wantMessage: "plan-history requires VIEW SERVER STATE. " + missingPermission + ": shop",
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
