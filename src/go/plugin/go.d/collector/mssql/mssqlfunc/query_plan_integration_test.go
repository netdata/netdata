// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// planLab has a database with recorded plans, and one that a restricted login cannot open.
type planLab struct {
	*sessionLab
	shop, hidden string
}

func newPlanLab(t *testing.T) *planLab {
	t.Helper()
	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	suffix := time.Now().UnixNano()
	lab := &planLab{
		sessionLab: &sessionLab{
			dsn: dsn,
		},
		shop:   fmt.Sprintf("nd_plans ]'%d", suffix),
		hidden: fmt.Sprintf("nd_hidden_%d", suffix),
	}
	lab.admin, err = sql.Open("sqlserver", dsn.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = lab.admin.Close() })
	require.NoError(t, lab.admin.QueryRowContext(
		t.Context(),
		"SELECT CONVERT(INT, SERVERPROPERTY('ProductMajorVersion'))",
	).Scan(&lab.info.MajorVersion))

	for _, name := range []string{lab.shop, lab.hidden} {
		quoted := strings.TrimSuffix(databasePrefix(name), ".")
		lab.exec(t, "USE master; CREATE DATABASE "+quoted)
		t.Cleanup(func() {
			_, err := lab.admin.ExecContext(
				context.Background(),
				"USE master; ALTER DATABASE "+quoted+" SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE "+quoted,
			)
			assert.NoError(t, err)
		})
		lab.exec(t, "USE master; ALTER DATABASE "+quoted+" SET QUERY_STORE = ON (QUERY_CAPTURE_MODE = ALL)")
	}
	// Customer 1 has nearly all orders. Customers 2 to 1001 have one each.
	lab.run(t, `
CREATE TABLE dbo.orders (id INT IDENTITY PRIMARY KEY, customer INT NOT NULL, status INT NOT NULL, pad CHAR(100) NOT NULL DEFAULT 'x');
INSERT dbo.orders (customer, status)
SELECT TOP 201000 CASE WHEN n <= 1000 THEN n + 1 ELSE 1 END, n % 3
FROM (SELECT ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns AS a CROSS JOIN sys.all_columns AS b) AS numbers;
CREATE INDEX ix_customer ON dbo.orders (customer);
CREATE TABLE dbo.customers (id INT PRIMARY KEY, email VARCHAR(100) NOT NULL);
INSERT dbo.customers SELECT id, CONCAT('user', id, '@example.com') FROM dbo.orders WHERE id <= 2000;`)
	lab.run(t, `CREATE PROCEDURE dbo.customer_orders @customer INT AS
SELECT COUNT(pad) AS changed_plan FROM dbo.orders WHERE customer = @customer AND status = 1`)
	return lab
}

// run runs a batch in the shop database.
func (l *planLab) run(t *testing.T, batch string) {
	t.Helper()
	_, err := l.admin.ExecContext(
		t.Context(),
		"EXEC "+databasePrefix(l.shop)+"sys.sp_executesql @batch",
		sql.Named("batch", batch),
	)
	require.NoError(t, err)
}

func (l *planLab) call(
	t *testing.T,
	db Queryer,
	cfg FunctionsConfig,
	method string,
	selections map[string]string,
) *funcapi.FunctionResponse {
	t.Helper()
	values := make(map[string][]string)
	for name, value := range selections {
		values[name] = []string{value}
	}
	payload, err := json.Marshal(map[string]any{
		"selections": values,
	})
	require.NoError(t, err)
	router := newRouter(&testDeps{
		db:   db,
		info: l.info,
	}, logger.New(), cfg)
	if method == runningQueriesMethodID {
		return router.Handle(t.Context(), method, funcapi.ResolvedParams{})
	}
	return router.HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method:  method,
		Payload: payload,
	})
}

// find returns the row of the query whose text has the marker. It waits, because SQL Server records runs with a delay.
func (l *planLab) find(t *testing.T, db Queryer, method, marker string) map[string]any {
	t.Helper()
	var found map[string]any
	waitFor(t, func() bool {
		for _, row := range planHistoryRows(t, l.call(t, db, FunctionsConfig{}, method, nil)) {
			if text, _ := row["Query"].(string); strings.Contains(text, marker) {
				found = row
				return true
			}
		}
		return false
	}, "%s has no query with %s", method, marker)
	return found
}

// waitFor calls ready until it returns true. Unlike require.Eventually it stays on the goroutine of the test, so ready
// can use require, and never runs after the test has ended.
func waitFor(t *testing.T, ready func() bool, format string, args ...any) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if ready() {
			return
		}
	}
	require.Failf(t, "timeout", format, args...)
}

// Creates its own databases and a login, and drops them. Run with MSSQL_DSN of a login that may create them and
// go test -tags=integration -run TestIntegration_QueryPlans.
func TestIntegration_QueryPlans(t *testing.T) {
	lab := newPlanLab(t)
	if lab.info.MajorVersion >= 16 {
		lab.run(t, "ALTER DATABASE SCOPED CONFIGURATION SET PARAMETER_SENSITIVE_PLAN_OPTIMIZATION = OFF")
	}

	// The seek is the best plan for a customer with one order. The plan for customer 1 reads the whole table. SQL Server
	// sometimes compiles a single run again. With the same customer it gets the same plan.
	orders := func(count, customer int) {
		t.Helper()
		lab.run(t, fmt.Sprintf(`DECLARE @r TABLE (n INT); DECLARE @i INT = 0;
WHILE @i < %d BEGIN INSERT @r EXEC dbo.customer_orders %d; SET @i += 1; END`, count, customer))
	}
	lab.run(t, "EXEC sp_recompile N'dbo.customer_orders'")
	orders(20, 5)
	lab.run(t, "EXEC sp_recompile N'dbo.customer_orders'")
	orders(6, 1)

	t.Run("a plan change with its cost", func(t *testing.T) {
		row := lab.find(t, lab.admin, planHistoryMethodID, "changed_plan")

		assert.Equal(t, lab.shop, row["Database"])
		assert.Equal(t, "dbo.customer_orders", row["Procedure"])
		assert.Equal(t, int64(1), row["Changes"])
		assert.Nil(t, row["Note"])
		assert.Equal(t, []any{int64(20), int64(6)}, []any{row["Runs Before"], row["Runs After"]})
		for _, plan := range []struct{ id, runs, duration, reads, rows string }{
			{"Previous Plan ID", "Runs Before", "Duration Before", "Reads Before", "Rows Before"},
			{"Plan ID", "Runs After", "Duration After", "Reads After", "Rows After"},
		} {
			var runs int64
			var duration, reads, rows float64
			require.NoError(t, lab.admin.QueryRowContext(t.Context(), fmt.Sprintf(`
SELECT SUM(count_executions),
       SUM(avg_duration * count_executions) / SUM(count_executions) / 1000,
       SUM(avg_logical_io_reads * count_executions) / SUM(count_executions),
       SUM(avg_rowcount * count_executions) / SUM(count_executions)
FROM %ssys.query_store_runtime_stats WHERE plan_id = @plan`, databasePrefix(lab.shop)), sql.Named("plan", row[plan.id])).
				Scan(&runs, &duration, &reads, &rows))
			assert.Equal(t, runs, row[plan.runs])
			assert.InDelta(t, duration, row[plan.duration], 0.001)
			assert.InDelta(t, reads, row[plan.reads], 0.001)
			assert.InDelta(t, rows, row[plan.rows], 0.001)
		}
		slower := row["Duration After"].(float64) - row["Duration Before"].(float64)
		assert.InDelta(t, float64(row["Runs After"].(int64))*slower, row["Extra Time"], 0.01)
		assert.Positive(t, row["Extra CPU"])
		assert.Positive(t, row["Extra Reads"])
		assert.NotContains(t, row, "Previous Plan")
		assert.NotContains(t, row, "Plan")
	})

	t.Run("a query that only waited is below one that needs more CPU", func(t *testing.T) {
		waited := func() { lab.run(t, "SELECT MAX(qty) AS only_waited FROM dbo.stock WHERE sku = 1") }
		lab.run(t, `CREATE TABLE dbo.stock (id INT PRIMARY KEY, sku INT NOT NULL, qty INT NOT NULL);
INSERT dbo.stock SELECT id, id, 0 FROM dbo.customers WHERE id <= 100;`)
		waited()
		lab.run(t, "CREATE INDEX ix_sku ON dbo.stock (sku) INCLUDE (qty)")
		blocker, err := lab.admin.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		_, err = blocker.ExecContext(t.Context(), "UPDATE "+databasePrefix(lab.shop)+"dbo.stock SET qty += 1")
		require.NoError(t, err)
		time.AfterFunc(2*time.Second, func() { _ = blocker.Rollback() })
		waited()
		lab.find(t, lab.admin, planHistoryMethodID, "only_waited")

		order := func(sort string) []string {
			var queries []string
			for _, row := range planHistoryRows(t, lab.call(t, lab.admin, FunctionsConfig{}, planHistoryMethodID, map[string]string{
				paramSort: sort,
			})) {
				for _, marker := range []string{"only_waited", "changed_plan"} {
					if strings.Contains(row["Query"].(string), marker) {
						queries = append(queries, marker)
					}
				}
			}
			return queries
		}
		assert.Equal(t, []string{"changed_plan", "only_waited"}, order(""))
		assert.Equal(t, []string{"only_waited", "changed_plan"}, order(planHistoryExtraTime))
	})

	t.Run("rows open their query and plan", func(t *testing.T) {
		change := lab.find(t, lab.admin, planHistoryMethodID, "changed_plan")
		history := lab.find(t, lab.admin, queryHistoryMethodID, "changed_plan")
		top := lab.find(t, lab.admin, topQueriesMethodID, "changed_plan")
		assert.Equal(t, change[planIDColumn], history[planIDColumn], "the last run used the new plan")

		changes := planHistoryRows(t, lab.call(t, lab.admin, FunctionsConfig{}, planHistoryMethodID, map[string]string{
			paramStatement: history[statementIDColumn].(string),
		}))
		require.Len(t, changes, 1)
		assert.Equal(t, change[rowIDColumn], changes[0][rowIDColumn])

		for name, tc := range map[string]struct {
			statement, plan any
			operator        string
		}{
			"new plan":                 {change[statementIDColumn], change[planIDColumn], "Clustered Index Scan"},
			"previous plan":            {change[statementIDColumn], change[planHistoryPreviousPlanID], "Key Lookup"},
			"last plan":                {history[statementIDColumn], history[planIDColumn], "Clustered Index Scan"},
			"plan with the most time":  {top[statementIDColumn], "auto", "Clustered Index Scan"},
			"query without a plan yet": {top[statementIDColumn], "", "Clustered Index Scan"},
		} {
			t.Run(name, func(t *testing.T) {
				response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, map[string]string{
					paramStatement: tc.statement.(string),
					paramPlan:      tc.plan.(string),
				})
				rows := planHistoryRows(t, response)
				var operators []any
				var cost float64
				for _, row := range rows {
					operators = append(operators, row["Operator"])
					if share, ok := row["Cost %"].(float64); ok {
						cost += share
					}
				}
				assert.Contains(t, operators, tc.operator)
				assert.InDelta(t, 100, cost, 0.1)
				_, statement := planOptionNames(response.RequiredParams[0])
				assert.Equal(t, tc.statement, statement)
				plans, plan := planOptionNames(response.RequiredParams[1])
				assert.Len(t, plans, 3)
				if tc.plan == "" {
					tc.plan = queryPlanAuto
				}
				assert.Equal(t, tc.plan, plan)
				assert.Contains(t, response.Help, "procedure dbo.customer_orders")
			})
		}
	})

	t.Run("values that the query text does not have", func(t *testing.T) {
		const secret = "user7@example.com"
		lab.run(
			t,
			`EXEC sp_executesql N'SELECT COUNT(*) AS recompiled_value FROM dbo.customers WHERE email = @email AND id > 5 OPTION (RECOMPILE)', N'@email VARCHAR(100)', '`+secret+`'`,
		)
		lab.run(
			t,
			`EXEC sp_executesql N'SELECT COUNT(*) AS compiled_value FROM dbo.customers WHERE email = @email', N'@email VARCHAR(100)', '`+secret+`'`,
		)
		for _, marker := range []string{"recompiled_value", "compiled_value FROM dbo.customers WHERE email = @email"} {
			var id queryStoreStatement
			id.database = lab.shop
			waitFor(t, func() bool {
				return lab.admin.QueryRowContext(t.Context(), fmt.Sprintf(`
SELECT TOP 1 q.query_id FROM %[1]ssys.query_store_query q
JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id
WHERE t.query_sql_text LIKE N'(@email%%' + @marker + N'%%' AND EXISTS (SELECT 1 FROM %[1]ssys.query_store_plan p WHERE p.query_id = q.query_id)`,
					databasePrefix(lab.shop)), sql.Named("marker", marker)).Scan(&id.queryID) == nil
			}, "no plan for %s", marker)
			for _, show := range []bool{false, true} {
				response := lab.call(t, lab.admin, FunctionsConfig{
					QueryPlan: QueryPlanConfig{
						ShowValues: show,
					},
				}, queryPlanMethodID, map[string]string{
					paramStatement: id.optionID(),
				})
				require.Equal(t, 200, response.Status, response.Message)
				raw, err := json.Marshal(response)
				require.NoError(t, err)
				assert.Equal(t, show, strings.Contains(string(raw), secret), "%s, show %t", marker, show)
			}
		}
	})

	// SQL Server writes some of these values without quotes, so that they look like names.
	t.Run("values of all types that the query text does not have", func(t *testing.T) {
		lab.run(
			t,
			`CREATE TABLE dbo.typed (id INT, c1 MONEY, c2 SMALLMONEY, c3 UNIQUEIDENTIFIER, c4 SQL_VARIANT, c5 HIERARCHYID,
  c6 DATETIME2, c7 VARBINARY(20), c8 FLOAT, c9 REAL, c10 DATETIMEOFFSET, c11 TIME, c12 BIGINT, c13 GEOGRAPHY)`,
		)
		lab.run(
			t,
			`DECLARE @variant SQL_VARIANT = N'Jane4242 Roe [secret4242] ''and4242'' (4242)', @place GEOGRAPHY = geography::Point(42.42, 4.242, 4326);
EXEC sp_executesql N'SELECT COUNT(*) AS typed_values FROM dbo.typed WHERE c1 = @p1 OR c1 > -@p1 OR c2 = @p2 OR c3 = @p3 OR c4 = @p4 OR c5 = @p5
  OR c6 = @p6 OR c7 = @p7 OR c8 = @p8 OR c9 = @p9 OR c10 = @p10 OR c11 = @p11 OR c12 = @p12 OR c13.STEquals(@p13) = 1 OPTION (RECOMPILE)',
  N'@p1 MONEY, @p2 SMALLMONEY, @p3 UNIQUEIDENTIFIER, @p4 SQL_VARIANT, @p5 HIERARCHYID, @p6 DATETIME2, @p7 VARBINARY(20), @p8 FLOAT, @p9 REAL,
    @p10 DATETIMEOFFSET, @p11 TIME, @p12 BIGINT, @p13 GEOGRAPHY',
  4242.5, 424.2, '42424242-8B86-D011-B42D-00C04FC964FF', @variant, '/42/42/', '2042-04-24T04:24:42.4242', 0x424242, 4.2424E42, 4.24E-4,
  '2042-04-24T04:24:42.42+04:20', '04:24:42.4242', 4242424242, @place`,
		)
		row := lab.find(t, lab.admin, queryHistoryMethodID, "typed_values")
		for _, show := range []bool{false, true} {
			response := lab.call(t, lab.admin, FunctionsConfig{
				QueryPlan: QueryPlanConfig{
					ShowValues: show,
				},
			}, queryPlanMethodID, map[string]string{
				paramStatement: row[statementIDColumn].(string),
			})
			require.Equal(t, 200, response.Status, response.Message)
			var conditions, details strings.Builder
			for _, operator := range planHistoryRows(t, response) {
				fmt.Fprintln(&conditions, operator["Conditions"])
				fmt.Fprintln(&details, operator["Details"])
			}
			assert.Contains(t, conditions.String(), "typed.c4 = ")
			assert.Contains(t, details.String(), "typed.c13.STEquals(")
			assert.Equal(t, show, strings.Contains(details.String(), "POINT"), details.String())
			for _, value := range []string{"42", "Jane", "secret"} {
				assert.Equal(
					t,
					show,
					strings.Contains(conditions.String(), value),
					"%s, show %t: %s",
					value,
					show,
					conditions.String(),
				)
			}
		}
	})

	t.Run("ambiguous numeric values in a recompiled plan", func(t *testing.T) {
		lab.run(t, `CREATE TABLE dbo.numbers (id INT, other INT, variant SQL_VARIANT);
DECLARE @val SQL_VARIANT = N'1e-400000', @text SQL_VARIANT = N'1_2e0';
EXEC sp_executesql N'SELECT COUNT(*) AS numeric_lookalikes FROM dbo.numbers WHERE id = -(7) OR other = @id
 OR variant = @val OR variant = @text OR other = 0 OR id = 12 OPTION (RECOMPILE)',
 N'@id INT, @val SQL_VARIANT, @text SQL_VARIANT', 7, @val, @text`)
		row := lab.find(t, lab.admin, queryHistoryMethodID, "numeric_lookalikes")
		for _, show := range []bool{false, true} {
			response := lab.call(t, lab.admin, FunctionsConfig{
				QueryPlan: QueryPlanConfig{ShowValues: show},
			}, queryPlanMethodID, map[string]string{paramStatement: row[statementIDColumn].(string)})
			require.Equal(t, 200, response.Status, response.Message)
			var conditions strings.Builder
			for _, operator := range planHistoryRows(t, response) {
				fmt.Fprintln(&conditions, operator["Conditions"])
			}
			for _, value := range []string{"other = 7", "1e-400000", "1_2e0"} {
				assert.Equal(t, show, strings.Contains(conditions.String(), value), "%s in %s", value, conditions.String())
			}
		}
	})

	t.Run("the condition of IF EXISTS has operators", func(t *testing.T) {
		lab.run(t, "IF EXISTS (SELECT 1 AS if_exists FROM dbo.customers WHERE id = 7) SELECT 1")
		row := lab.find(t, lab.admin, queryHistoryMethodID, "if_exists")

		response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, map[string]string{
			paramStatement: row[statementIDColumn].(string),
		})
		require.Equal(t, 200, response.Status, response.Message)
		assert.Greater(t, len(response.Data.([][]any)), 1)
	})

	t.Run("databases without Query Store are named", func(t *testing.T) {
		off := lab.hidden + "_off"
		lab.exec(t, "USE master; CREATE DATABASE "+off)
		defer lab.exec(t, "USE master; DROP DATABASE "+off)
		lab.exec(t, "USE master; ALTER DATABASE "+off+" SET QUERY_STORE = OFF")
		for _, method := range []string{
			queryPlanMethodID, planHistoryMethodID, topQueriesMethodID, queryHistoryMethodID,
		} {
			response := lab.call(t, lab.admin, FunctionsConfig{}, method, nil)
			require.Equal(t, 200, response.Status, response.Message)
			assert.Contains(t, response.Help, "Query Store is off: ", method)
			assert.Contains(t, response.Help, off, method)
		}
	})

	t.Run("a query has the same text in every table", func(t *testing.T) {
		// The list of the parameters alone is longer than a cell.
		names, args := make([]string, 500), make([]any, 500)
		for i := range names {
			names[i], args[i] = fmt.Sprintf("@id%d", i), sql.Named(fmt.Sprintf("id%d", i), i)
		}
		statement := "SELECT COUNT(*) AS same_text FROM dbo.orders WHERE id IN (" + strings.Join(names, ",") + ")"
		session := lab.open(t, "same-text")
		session.exec("USE " + strings.TrimSuffix(databasePrefix(lab.shop), "."))
		session.exec("BEGIN TRANSACTION")
		session.exec(statement, args...)

		var row map[string]any
		for _, method := range []string{runningQueriesMethodID, queryHistoryMethodID, topQueriesMethodID} {
			row = lab.find(t, lab.admin, method, "same_text")
			assert.Equal(t, statement, row["Query"], method)
		}
		response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, map[string]string{
			paramStatement: row[statementIDColumn].(string),
		})
		require.Equal(t, 200, response.Status, response.Message)
		assert.Contains(t, response.Help, "Query: (@id", "the page of the query has the full text")
		_, selected := planOptionNames(response.RequiredParams[0])
		assert.Equal(t, row[statementIDColumn], selected)
		for _, option := range response.RequiredParams[0].Options {
			if option.ID == selected {
				assert.Contains(t, option.Name, "SELECT COUNT(*) AS same_text")
			}
		}
	})

	t.Run("a plan that comes back within an interval", func(t *testing.T) {
		lab.run(t, `CREATE PROCEDURE dbo.back_and_forth @customer INT AS
SELECT COUNT(pad) AS returned_plan FROM dbo.orders WHERE customer = @customer AND status = 1`)
		for _, customer := range []int{5, 1, 5} {
			lab.run(t, "EXEC sp_recompile N'dbo.back_and_forth'")
			lab.run(t, fmt.Sprintf(`DECLARE @r TABLE (n INT); DECLARE @i INT = 0;
WHILE @i < 3 BEGIN INSERT @r EXEC dbo.back_and_forth %d; SET @i += 1; END; WAITFOR DELAY '00:00:00.050'`, customer))
		}
		var changes []map[string]any
		waitFor(t, func() bool {
			changes = nil
			for _, row := range planHistoryRows(t, lab.call(t, lab.admin, FunctionsConfig{}, planHistoryMethodID, nil)) {
				if text, _ := row["Query"].(string); strings.Contains(text, "returned_plan") {
					changes = append(changes, row)
				}
			}
			return len(changes) == 2
		}, "the plan went and came back")
		if changes[0]["Runs After"] == int64(0) {
			slices.Reverse(changes)
		}
		there, back := changes[0], changes[1]
		assert.Equal(t, []any{int64(0), int64(3)}, []any{there["Runs Before"], there["Runs After"]})
		assert.Equal(t, []any{int64(3), int64(0)}, []any{back["Runs Before"], back["Runs After"]})
		assert.Equal(t, there["Plan ID"], back["Previous Plan ID"])
		for _, change := range changes {
			assert.Nil(t, change["Extra Time"])
			assert.Equal(t, planHistoryMixedNote, change["Note"])
		}
	})

	t.Run("a plan ID shows the plan of that compile", func(t *testing.T) {
		values := map[string]int{
			"ON":  101,
			"OFF": 202,
		}
		for setting, value := range values {
			lab.run(t, fmt.Sprintf(
				"SET ARITHABORT %s; EXEC sp_executesql N'SELECT pad AS two_settings FROM dbo.orders WHERE id = @id', N'@id INT', %d",
				setting,
				value,
			))
		}
		owners := make(map[string]string)
		plans := make(map[string]string)
		waitFor(t, func() bool {
			rows, err := lab.admin.QueryContext(t.Context(), fmt.Sprintf(`
SELECT CONVERT(VARCHAR(20), p.plan_id), CONVERT(VARCHAR(20), p.query_id), CASE WHEN p.query_plan LIKE N'%%ParameterCompiledValue="(101)"%%' THEN N'101' ELSE N'202' END
FROM %[1]ssys.query_store_plan p
JOIN %[1]ssys.query_store_query q ON q.query_id = p.query_id
JOIN %[1]ssys.query_store_query_text t ON t.query_text_id = q.query_text_id
WHERE t.query_sql_text LIKE N'(@id int)SELECT pad AS two_settings%%'`, databasePrefix(lab.shop)))
			require.NoError(t, err)
			defer rows.Close()
			for rows.Next() {
				var id, owner, value string
				require.NoError(t, rows.Scan(&id, &owner, &value))
				owners[id] = owner
				plans[id] = value
			}
			require.NoError(t, rows.Err())
			return len(plans) == 2
		}, "the query has no plan for each setting")
		row := lab.find(t, lab.admin, queryHistoryMethodID, "two_settings")
		for id, value := range plans {
			response := lab.call(t, lab.admin, FunctionsConfig{
				QueryPlan: QueryPlanConfig{
					ShowValues: true,
				},
			}, queryPlanMethodID, map[string]string{
				paramStatement: row[statementIDColumn].(string),
				paramPlan:      id,
			})
			require.Equal(t, 200, response.Status, response.Message)
			assert.Contains(t, response.Help, "2 runs with this plan")
			assert.Contains(t, response.Help, "@id = "+value)
			assert.Contains(t, response.Help, "(this is plan "+id+" for query ID "+owners[id]+")")
		}
	})

	t.Run("a cursor has one plan", func(t *testing.T) {
		for range 2 {
			lab.run(t, `DECLARE c CURSOR STATIC FOR SELECT id AS cursor_query FROM dbo.customers WHERE id > 1990;
DECLARE @id INT; OPEN c; FETCH NEXT FROM c INTO @id; FETCH NEXT FROM c INTO @id; CLOSE c; DEALLOCATE c;`)
		}
		row := lab.find(t, lab.admin, queryHistoryMethodID, "cursor_query")

		response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, map[string]string{
			paramStatement: row[statementIDColumn].(string),
		})
		require.Equal(t, 200, response.Status, response.Message)
		plans, _ := planOptionNames(response.RequiredParams[1])
		assert.Len(t, plans, 2, "auto and the only plan")
		assert.Contains(t, response.Help, "6 runs with this plan", "2 times OPEN and 2 times 2 FETCH")
		assert.Contains(t, response.Help, "SQL Server counts its OPEN and FETCH statements as separate runs")
		for _, change := range planHistoryRows(t, lab.call(t, lab.admin, FunctionsConfig{}, planHistoryMethodID, nil)) {
			assert.NotContains(t, change["Query"], "cursor_query")
		}
	})

	t.Run("variants of a parameter-sensitive plan are no change", func(t *testing.T) {
		if lab.info.MajorVersion < 16 {
			t.Skip("SQL Server 2022 added them")
		}
		lab.run(t, "ALTER DATABASE SCOPED CONFIGURATION SET PARAMETER_SENSITIVE_PLAN_OPTIMIZATION = ON")
		for range 2 {
			for _, customer := range []int{5, 1} {
				lab.run(
					t,
					fmt.Sprintf(
						`EXEC sp_executesql N'SELECT COUNT(pad) AS variant_query FROM dbo.orders WHERE customer = @c AND status = 1', N'@c INT', %d`,
						customer,
					),
				)
			}
		}
		var variants int
		waitFor(t, func() bool {
			err := lab.admin.QueryRowContext(t.Context(), fmt.Sprintf(
				"SELECT COUNT(DISTINCT query_variant_query_id) FROM %ssys.query_store_query_variant",
				databasePrefix(lab.shop),
			)).Scan(&variants)
			return err == nil && variants >= 2
		}, "no variants")
		seen := 0
		for _, row := range planHistoryRows(t, lab.call(t, lab.admin, FunctionsConfig{}, queryHistoryMethodID, nil)) {
			if text, _ := row["Query"].(string); strings.Contains(text, "variant_query") &&
				strings.Contains(text, "PLAN PER VALUE") {
				seen++
				response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, map[string]string{
					paramStatement: row[statementIDColumn].(string),
				})
				require.Equal(t, 200, response.Status, response.Message)
				assert.Contains(t, response.Help, "SQL Server keeps several variants of this query")
			}
		}
		assert.Equal(t, variants, seen)
		for _, change := range planHistoryRows(t, lab.call(t, lab.admin, FunctionsConfig{}, planHistoryMethodID, nil)) {
			assert.NotContains(t, change["Query"], "variant_query")
		}
	})

	t.Run("restricted login", func(t *testing.T) {
		login := lab.newLogin(t)
		lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", lab.info.serverStatePermission(), login.name))
		lab.run(t, fmt.Sprintf("CREATE USER [%[1]s] FOR LOGIN [%[1]s]", login.name))

		change := lab.find(t, login.db, planHistoryMethodID, "changed_plan")
		assert.Nil(t, change["Procedure"], "the login cannot see definitions")
		var notices []string
		for _, row := range planHistoryRows(t, lab.call(t, login.db, FunctionsConfig{}, planHistoryMethodID, nil)) {
			if row[statementIDColumn] == noStatementID {
				notices = append(notices, row["Query"].(string))
			}
		}
		assert.True(t, hasNotice(notices, missingDatabaseAccess(login.name, planHistoryName), lab.hidden), "%v", notices)

		selections := map[string]string{
			paramStatement: change[statementIDColumn].(string),
			paramPlan:      change[planIDColumn].(string),
		}
		response := lab.call(t, login.db, FunctionsConfig{}, queryPlanMethodID, selections)
		require.Equal(t, 200, response.Status, response.Message)
		assert.Contains(t, response.Help, lab.hidden)
		assert.NotContains(t, response.Help, "procedure")

		lab.exec(t, fmt.Sprintf("USE master; GRANT VIEW ANY DEFINITION TO [%s]", login.name))
		response = lab.call(t, login.db, FunctionsConfig{}, queryPlanMethodID, selections)
		assert.Contains(t, response.Help, "procedure dbo.customer_orders")

		response = lab.call(t, login.db, FunctionsConfig{}, queryPlanMethodID, map[string]string{
			paramStatement: statementID(lab.hidden, 1),
		})
		assert.Equal(t, 403, response.Status, response.Message)
		assert.Contains(t, response.Message, missingDatabaseAccess(login.name, queryPlanName).of(lab.hidden))
	})

	t.Run("a schema change in an open transaction does not block", func(t *testing.T) {
		change := lab.find(t, lab.admin, planHistoryMethodID, "changed_plan")
		tx, err := lab.admin.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(
			t.Context(),
			"EXEC "+databasePrefix(lab.shop)+"sys.sp_executesql @batch",
			sql.Named("batch", "ALTER PROCEDURE dbo.customer_orders @customer INT AS SELECT 1"),
		)
		require.NoError(t, err)

		started := time.Now()
		assert.Nil(t, lab.find(t, lab.admin, planHistoryMethodID, "changed_plan")["Procedure"])
		response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, map[string]string{
			paramStatement: change[statementIDColumn].(string),
		})
		require.Equal(t, 200, response.Status, response.Message)
		assert.Less(t, time.Since(started), 10*time.Second)
	})

	t.Run("a forced plan that fails", func(t *testing.T) {
		change := lab.find(t, lab.admin, planHistoryMethodID, "changed_plan")
		lab.run(t, fmt.Sprintf("EXEC sp_query_store_force_plan %d, %d", change["Query ID"], change["Previous Plan ID"]))
		lab.run(t, "DROP INDEX ix_customer ON dbo.orders")
		orders(1, 5)

		selections := map[string]string{
			paramStatement: change[statementIDColumn].(string),
			paramPlan:      strconv.FormatInt(change["Previous Plan ID"].(int64), 10),
		}
		// SQL Server can try more than once.
		var failures int64
		var reason string
		waitFor(t, func() bool {
			require.NoError(t, lab.admin.QueryRowContext(t.Context(), fmt.Sprintf(
				"SELECT force_failure_count, last_force_failure_reason_desc FROM %ssys.query_store_plan WHERE plan_id = @plan",
				databasePrefix(lab.shop),
			), sql.Named("plan", change["Previous Plan ID"])).Scan(&failures, &reason))
			return failures > 0
		}, "SQL Server did not try to force the plan")
		response := lab.call(t, lab.admin, FunctionsConfig{}, queryPlanMethodID, selections)
		require.Equal(t, 200, response.Status, response.Message)
		assert.Equal(t, "NO_INDEX", reason)
		assert.Contains(
			t,
			response.Help,
			fmt.Sprintf("It failed to do so %s, last because of %s", formatCount(failures, "time", "times"), reason),
		)
	})
}
