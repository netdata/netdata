// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Query Store may report ON before it captures the first execution. Wait
// for a separate marker so measured statements run exactly the requested times.
func waitForQueryCapture(t *testing.T, db *sql.DB, database string) {
	t.Helper()
	const marker = "SELECT COUNT(*) AS netdata_capture_probe FROM sys.objects"
	prefix := databasePrefix(database)
	waitFor(t, func() bool {
		_, err := db.ExecContext(t.Context(), "EXEC "+prefix+"sys.sp_executesql @batch", sql.Named("batch", marker))
		require.NoError(t, err)
		var count int
		err = db.QueryRowContext(t.Context(), fmt.Sprintf(`
SELECT COUNT(*)
FROM %[1]ssys.query_store_query_text t
JOIN %[1]ssys.query_store_query q ON q.query_text_id = t.query_text_id
JOIN %[1]ssys.query_store_plan p ON p.query_id = q.query_id
JOIN %[1]ssys.query_store_runtime_stats s ON s.plan_id = p.plan_id
WHERE t.query_sql_text = @marker`, prefix), sql.Named("marker", marker)).Scan(&count)
		require.NoError(t, err)
		return count > 0
	}, "Query Store did not capture the probe in %s", database)
}

// Creates its own databases and drops them. Run with MSSQL_DSN of a login that may create databases and
// go test -tags=integration -run TestIntegration_QueryHistory.
func TestIntegration_QueryHistory(t *testing.T) {
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	// Registered first, so it runs after the databases are dropped.
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	serverNow := func() int64 {
		t.Helper()
		var now time.Time
		require.NoError(t, db.QueryRowContext(ctx, "SELECT SYSDATETIMEOFFSET()").Scan(&now))
		return now.Unix()
	}

	suffix := time.Now().UnixNano()
	online, offline := fmt.Sprintf("nd_історія ]'%d", suffix), fmt.Sprintf("nd_offline_%d", suffix)
	for _, name := range []string{online, offline} {
		quoted := "[" + strings.ReplaceAll(name, "]", "]]") + "]"
		exec("CREATE DATABASE " + quoted)
		t.Cleanup(func() {
			// Dropping an offline database leaves its files behind.
			_, err := db.ExecContext(
				context.Background(),
				"ALTER DATABASE "+quoted+" SET ONLINE; DROP DATABASE "+quoted,
			)
			assert.NoError(t, err)
		})
		exec("ALTER DATABASE " + quoted + " SET QUERY_STORE = ON (QUERY_CAPTURE_MODE = ALL)")
	}
	exec("ALTER DATABASE [" + offline + "] SET OFFLINE WITH ROLLBACK IMMEDIATE")

	run := func(query string) {
		t.Helper()
		exec("EXEC [" + strings.ReplaceAll(online, "]", "]]") + "].sys.sp_executesql N'" + query + "'")
	}
	// Whole seconds, with a second to spare on each side of a boundary.
	pause := func() { time.Sleep(2 * time.Second) }

	waitForQueryCapture(t, db, online)
	beforeFirst := serverNow()
	pause()
	run("SELECT COUNT(*) AS first_query FROM sys.objects")
	pause()
	between := serverNow()
	pause()
	run("SELECT COUNT(*) AS second_query FROM sys.objects")
	pause()
	run("SELECT COUNT(*) AS second_query FROM sys.objects")
	pause()
	afterSecond := serverNow()

	for name, tc := range map[string]struct {
		after, before int64
		want          map[string]int64
	}{
		"whole timeframe":   {beforeFirst, afterSecond, map[string]int64{"first_query": 1, "second_query": 2}},
		"first query only":  {beforeFirst, between, map[string]int64{"first_query": 1}},
		"second query only": {between, afterSecond, map[string]int64{"second_query": 2}},
		"earlier":           {beforeFirst - 600, beforeFirst, map[string]int64{}},
	} {
		t.Run(name, func(t *testing.T) {
			response := callQueryHistory(ctx, db, QueryHistoryConfig{}, funcapi.RawMethodRequest{
				Args: []string{fmt.Sprintf("after:%d", tc.after), fmt.Sprintf("before:%d", tc.before)},
			})
			require.Equal(t, 200, response.Status, response.Message)

			index := make(map[string]int)
			for name, column := range response.Columns {
				index[name] = column.(map[string]any)["index"].(int)
			}
			got := make(map[string]int64)
			for _, row := range response.Data.([][]any) {
				if row[index["Database"]] != online {
					continue
				}
				for _, marker := range []string{"first_query", "second_query"} {
					if strings.Contains(row[index["Query"]].(string), marker) {
						got[marker] = row[index["Calls"]].(int64)
						first, last := row[index["First Execution"]].(int64), row[index["Last Execution"]].(int64)
						assert.GreaterOrEqual(t, first, tc.after*1000)
						assert.LessOrEqual(t, last, tc.before*1000)
						assert.Equal(t, marker == "second_query", last-first >= 1000, "time between the executions")
					}
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// Read as a login with the documented grants. Cover both a missing database user
// and an existing user denied access to Query Store.
func TestIntegration_QueryHistory_RestrictedLogin(t *testing.T) {
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	exec := func(query string) {
		t.Helper()
		_, err := db.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	serverNow := func() time.Time {
		t.Helper()
		var now time.Time
		require.NoError(t, db.QueryRowContext(ctx, "SELECT SYSDATETIMEOFFSET()").Scan(&now))
		return now
	}
	var majorVersion int
	require.NoError(t, db.QueryRowContext(
		ctx,
		"SELECT CONVERT(INT, SERVERPROPERTY('ProductMajorVersion'))",
	).Scan(&majorVersion))

	suffix := time.Now().UnixNano()
	login, password := fmt.Sprintf("nd_login_%d", suffix), "Nd1!"+rand.Text()
	exec("CREATE LOGIN [" + login + "] WITH PASSWORD = '" + password + "'")
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), "DROP LOGIN ["+login+"]")
		assert.NoError(t, err)
	})
	server := ServerInfo{
		MajorVersion: majorVersion,
	}
	exec("GRANT " + server.serverStatePermission() + " TO [" + login + "]")
	exec("GRANT VIEW ANY DEFINITION TO [" + login + "]")

	name := func(role string) string { return fmt.Sprintf("nd_%s_%d", role, suffix) }
	shop, noWaits, hidden, denied := name("shop"), name("nowaits"), name("hidden"), name("denied")
	run := func(database, query string) {
		t.Helper()
		exec("EXEC [" + database + "].sys.sp_executesql N'" + strings.ReplaceAll(query, "'", "''") + "'")
	}
	for _, database := range []string{shop, noWaits, hidden, denied} {
		exec("CREATE DATABASE [" + database + "]")
		t.Cleanup(func() {
			_, err := db.ExecContext(
				context.Background(),
				"ALTER DATABASE ["+database+"] SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE ["+database+"]",
			)
			assert.NoError(t, err)
		})
		if database != hidden {
			run(database, "CREATE USER ["+login+"] FOR LOGIN ["+login+"]")
		}
		run(database, `
CREATE TABLE dbo.items (
  id INT PRIMARY KEY,
  code VARCHAR(20) COLLATE SQL_Latin1_General_CP1_CI_AS NOT NULL INDEX ix_code,
  label VARCHAR(20) COLLATE Latin1_General_CI_AS NOT NULL INDEX ix_label,
  amount INT NOT NULL
);
INSERT dbo.items
SELECT TOP 2000 n, CONCAT('c', n), CONCAT('l', n), 1
FROM (SELECT ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS n FROM sys.all_columns) AS numbers;`)
		exec("ALTER DATABASE [" + database + "] SET QUERY_STORE = ON (QUERY_CAPTURE_MODE = ALL)")
	}
	run(denied, "DENY VIEW DATABASE STATE TO ["+login+"]")
	hasWaits := majorVersion >= 14
	if hasWaits {
		exec("ALTER DATABASE [" + noWaits + "] SET QUERY_STORE (WAIT_STATS_CAPTURE_MODE = OFF)")
	}

	waitForQueryCapture(t, db, shop)
	waitForQueryCapture(t, db, noWaits)
	start := serverNow().Add(-time.Second)
	for range 3 {
		run(
			shop,
			"SELECT COUNT(*) AS repeated_query FROM dbo.items AS a CROSS JOIN (SELECT TOP 50 id FROM dbo.items) AS b",
		)
	}
	run(shop, "EXEC sp_executesql N'SELECT id AS seek_query FROM dbo.items WHERE code = @p', N'@p NVARCHAR(20)', N'c7'")
	run(
		shop,
		"EXEC sp_executesql N'SELECT id AS column_query FROM dbo.items WHERE label = @p', N'@p NVARCHAR(20)', N'l7'",
	)
	run(shop, "EXEC sp_executesql N'SELECT id AS plain_query FROM dbo.items WHERE code = @p', N'@p VARCHAR(20)', 'c7'")

	// The same statement waits for a lock in two databases, until after the timeframe.
	blocker, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = blocker.Rollback() }()
	done := make(chan error, 2)
	for _, database := range []string{shop, noWaits} {
		_, err := blocker.ExecContext(ctx, "UPDATE ["+database+"].dbo.items SET amount = 2 WHERE id = 1")
		require.NoError(t, err)
		go func() {
			_, err := db.ExecContext(
				ctx,
				"EXEC ["+database+"].sys.sp_executesql N'SELECT SUM(amount) AS blocked_query FROM dbo.items'",
			)
			done <- err
		}()
	}
	time.Sleep(3 * time.Second)
	middle := serverNow()
	time.Sleep(2 * time.Second)
	require.NoError(t, blocker.Rollback())
	require.NoError(t, <-done)
	require.NoError(t, <-done)
	run(shop, "SELECT COUNT(*) AS later_query FROM dbo.items")
	end := serverNow().Add(time.Second)

	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	dsn.User = url.UserPassword(login, password)
	restricted, err := sql.Open("sqlserver", dsn.String())
	require.NoError(t, err)
	// Closed before the login is dropped.
	defer restricted.Close()
	restricted.SetMaxOpenConns(1)

	handler := newRouter(&testDeps{
		db:   restricted,
		info: server,
	}, logger.New(), FunctionsConfig{})
	type result map[string]map[string]any // values by column, by query
	read := func(sort string, after, before time.Time) (map[string]result, []string) {
		t.Helper()
		response := handler.HandleRaw(ctx, funcapi.RawMethodRequest{
			Method: queryHistoryMethodID,
			Args: []string{
				"__sort:" + sort,
				fmt.Sprintf("after:%d", after.Unix()),
				fmt.Sprintf("before:%d", before.Unix()),
			},
		})
		require.Equal(t, 200, response.Status, response.Message)
		assertQueryRowKeys(t, response)
		index := make(map[string]int)
		for name, column := range response.Columns {
			index[name] = column.(map[string]any)["index"].(int)
		}
		_, hasTotalWait := index["Total Wait"]
		_, hasLockWait := index["Lock Wait"]
		require.Equal(t, hasWaits, hasTotalWait)
		require.Equal(t, hasWaits, hasLockWait)
		results, notices := make(map[string]result), []string(nil)
		for _, row := range response.Data.([][]any) {
			text, _ := row[index["Query"]].(string)
			database, ok := row[index["Database"]].(string)
			if !ok {
				notices = append(notices, text)
				continue
			}
			if results[database] == nil {
				results[database] = make(result)
			}
			for _, marker := range []string{
				"repeated_query", "seek_query", "column_query", "plain_query", "blocked_query", "later_query",
			} {
				if strings.Contains(text, marker) {
					values := make(map[string]any)
					for name, i := range index {
						values[name] = row[i]
					}
					results[database][marker] = values
				}
			}
		}
		return results, notices
	}

	all, _ := read("totalTime", start, end)
	conversions := make(map[string]any)
	for marker, values := range all[shop] {
		conversions[marker] = values["Implicit Conversion"]
	}
	assert.Equal(t, map[string]any{
		"repeated_query": "None",
		"seek_query":     "Can prevent an index seek",
		"column_query":   "On a table column",
		"plain_query":    "None",
		"blocked_query":  "None",
		"later_query":    "None",
	}, conversions)
	assert.EqualValues(t, 3, all[shop]["repeated_query"]["Calls"])

	// The sums of the store, each view read on its own.
	for marker, values := range all[shop] {
		var calls, reads int64
		var cpu float64
		from := fmt.Sprintf(`
JOIN [%[1]s].sys.query_store_plan p ON p.plan_id = s.plan_id
JOIN [%[1]s].sys.query_store_query q ON q.query_id = p.query_id
JOIN [%[1]s].sys.query_store_query_text qt ON qt.query_text_id = q.query_text_id
WHERE qt.query_sql_text LIKE '%%%[2]s%%'`, shop, marker)
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT SUM(count_executions), SUM(count_executions * avg_logical_io_reads), SUM(count_executions * avg_cpu_time) / 1000
FROM [`+shop+`].sys.query_store_runtime_stats s`+from).Scan(&calls, &reads, &cpu))
		assert.Equal(t, calls, values["Calls"], marker)
		assert.Equal(t, reads, values["Total Reads"], marker)
		assert.InDelta(t, cpu, values["Total CPU"], 0.001, marker)
		if !hasWaits {
			continue
		}
		var wait, lockWait float64
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT ISNULL(SUM(total_query_wait_time_ms), 0), ISNULL(SUM(IIF(wait_category = 3, total_query_wait_time_ms, 0)), 0)
FROM [`+shop+`].sys.query_store_wait_stats s`+from).Scan(&wait, &lockWait))
		assert.InDelta(t, wait, values["Total Wait"], 0.001, marker)
		assert.InDelta(t, lockWait, values["Lock Wait"], 0.001, marker)
	}

	sort := "totalTime"
	if hasWaits {
		sort = "totalLockWait"
	}
	early, notices := read(sort, start, middle)
	assert.Contains(t, early[shop], "repeated_query")
	assert.NotContains(t, early[shop], "later_query")
	if assert.Contains(t, early[shop], "blocked_query") {
		blocked := early[shop]["blocked_query"]
		assert.Greater(t, blocked["Last Execution"], middle.UnixMilli())
		if hasWaits {
			assert.Greater(t, blocked["Lock Wait"], 4000.0)
			assert.LessOrEqual(t, blocked["Lock Wait"], blocked["Total Time"])
		}
		assert.LessOrEqual(t, blocked["Interval Start"], blocked["Last Execution"])
		assert.GreaterOrEqual(t, blocked["Interval End"], blocked["Last Execution"])
	}
	require.Contains(t, early[noWaits], "blocked_query")
	assert.NotContains(t, early, hidden)
	assert.NotContains(t, early, denied)
	assert.True(t, hasNotice(notices, missingDatabaseAccess(login, queryHistoryName), hidden), "%v", notices)
	assert.True(t, hasNotice(notices, deniedInDatabase(login, login, "VIEW DATABASE STATE"), denied), "%v", notices)
	// Top Queries reads the same databases.
	databases := make(map[any]bool)
	var topNotices []string
	for _, row := range planHistoryRows(t, handler.HandleRaw(ctx, funcapi.RawMethodRequest{Method: topQueriesMethodID})) {
		if row["Database"] == nil {
			topNotices = append(topNotices, row["Query"].(string))
		}
		databases[row["Database"]] = true
	}
	assert.True(t, databases[shop])
	assert.False(t, databases[hidden])
	assert.True(t, hasNotice(topNotices, missingDatabaseAccess(login, topQueriesName), hidden), "%v", topNotices)
	assert.True(t, hasNotice(topNotices, deniedInDatabase(login, login, "VIEW DATABASE STATE"), denied), "%v", topNotices)
	if hasWaits {
		assert.Nil(t, early[noWaits]["blocked_query"]["Total Wait"])
		assert.Nil(t, early[noWaits]["blocked_query"]["Lock Wait"])
		assert.True(t, hasNotice(notices, missingWaits, noWaits), "%v", notices)
		exec("ALTER DATABASE [" + shop + "] SET QUERY_STORE (WAIT_STATS_CAPTURE_MODE = OFF)")
		historical, notices := read(sort, start, middle)
		assert.Equal(
			t,
			early[shop]["blocked_query"]["Lock Wait"],
			historical[shop]["blocked_query"]["Lock Wait"],
		)
		assert.False(t, hasNotice(notices, missingWaits, shop), "%v", notices)
	}

	// Execute the same plan on both sides of the window start. Flushing the
	// second execution must not change the first execution's contribution.
	run(shop, "EXEC sys.sp_query_store_flush_db")
	time.Sleep(2 * time.Second)
	after := serverNow()
	time.Sleep(time.Second)
	run(shop, "SELECT SUM(amount) AS blocked_query FROM dbo.items")
	before := serverNow().Add(time.Second)
	split, _ := read("totalTime", after, before)
	run(shop, "EXEC sys.sp_query_store_flush_db")
	flushed, _ := read("totalTime", after, before)
	require.Contains(t, split[shop], "blocked_query")
	require.Contains(t, flushed[shop], "blocked_query")
	for _, col := range []string{"Calls", "Total Reads", "Total Wait", "Lock Wait", "First Execution", "Last Execution"} {
		assert.Equal(t, flushed[shop]["blocked_query"][col], split[shop]["blocked_query"][col], col)
	}
	for _, col := range []string{"Total Time", "Total CPU"} {
		assert.InDelta(t, flushed[shop]["blocked_query"][col], split[shop]["blocked_query"][col], 0.001, col)
	}
}

// hasNotice reports whether a notice names the database for this reason. The server can have more databases, which are
// then in the same notice.
func hasNotice(notices []string, reason missingReason, database string) bool {
	beginning, _, _ := strings.Cut(reason.text, "\x00")
	return slices.ContainsFunc(notices, func(notice string) bool {
		return strings.HasPrefix(notice, beginning) && strings.Contains(notice, database)
	})
}
