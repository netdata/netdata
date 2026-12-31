// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssql

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// getDSN returns the DSN from MSSQL_DSN environment variable.
// If not set, the test is skipped.
func getDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("MSSQL_DSN")
	if dsn == "" {
		t.Skip("MSSQL_DSN environment variable not set")
	}
	// Tests put a login with few rights into the URL. With an ODBC string they would keep its login and prove nothing.
	require.True(t, strings.HasPrefix(dsn, "sqlserver://"), "MSSQL_DSN is not a sqlserver:// URL")
	return dsn
}

// Reserved performance instances are never databases, even if a database with that name exists.
func TestIntegration_ReservedCounterInstances(t *testing.T) {
	rows, err := openAdmin(t).QueryContext(t.Context(), queryPerformanceCounters)
	require.NoError(t, err)
	defer rows.Close()
	var databases bool
	var errorKinds []string
	for rows.Next() {
		var object, counter, instance string
		var value int64
		require.NoError(t, rows.Scan(&object, &counter, &instance, &value))
		switch {
		case strings.HasSuffix(object, ":Databases"):
			databases = true
			assert.NotContains(t, []string{"_Total", "mssqlsystemresource"}, instance, counter)
		case strings.HasSuffix(object, ":SQL Errors"):
			errorKinds = append(errorKinds, instance)
		}
	}
	require.NoError(t, rows.Err())
	assert.True(t, databases)
	assert.ElementsMatch(
		t,
		[]string{"User Errors", "Info Errors", "DB Offline Errors", "Kill Connection Errors"},
		errorKinds,
	)
}

// A server that is short of memory for queries lets every query wait that needs a memory grant. The core metrics must
// not wait with them.
func TestIntegration_CoreQueriesNeedNoMemoryGrant(t *testing.T) {
	conn, err := openAdmin(t).Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.ExecContext(t.Context(), "SET SHOWPLAN_XML ON")
	require.NoError(t, err)
	grant := regexp.MustCompile(`SerialRequiredMemory="([0-9]+)"`)
	needsGrant := func(query string) bool {
		rows, err := conn.QueryContext(t.Context(), query)
		require.NoError(t, err)
		defer rows.Close()
		require.True(t, rows.Next(), query)
		var plan string
		require.NoError(t, rows.Scan(&plan))
		require.Contains(t, plan, "ShowPlanXML")
		return slices.ContainsFunc(grant.FindAllStringSubmatch(plan, -1), func(m []string) bool { return m[1] != "0" })
	}

	for _, query := range []string{
		querySessions, queryDatabaseStatus, queryPerformanceCounters, queryDatabaseSize, queryProcessMemory, queryOSMemory,
		querySchedulers, queryTempdbSpace, mssqlfunc.QuerySessionActivity, mssqlfunc.QueryOldestTransaction,
		queryDatabaseFiles, queryDatabaseIO, queryWaitStats, queryJobAccess, queryJobs,
	} {
		assert.False(t, needsGrant(query), query)
	}
	assert.True(t, needsGrant(queryLocksByResource), "the test does not see memory grants")
}

func TestIntegration_FullCollection(t *testing.T) {
	c := New()
	c.DSN = getDSN(t)
	c.Timeout = confopt.Duration(10 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	for i := range 3 {
		plan := collecttest.CollectPlan(t, c, engine)
		require.NotEmpty(t, plan.Actions)
		reader := c.MetricStore().Read()
		for _, metric := range []string{
			"batch_requests", "sql_compilations", "sql_recompilations", "user_connections",
		} {
			value, ok := reader.Value(metric, nil)
			require.True(t, ok, metric)
			assert.GreaterOrEqual(t, value, 0.0, metric)
			if metric == "user_connections" {
				assert.Positive(t, value, metric)
			}
		}
		if ratio, ok := reader.MeasureSet("buffer_cache_hit", nil); ok {
			assert.LessOrEqual(t, ratio.Values[0], 100.0)
		}
		// Every read except that of the sessions can fail without failing the cycle. Check actual samples.
		if c.currentServerInfo().hasProcessCPU() {
			for _, name := range []string{"cpu_user_ms", "cpu_system_ms"} {
				value, ok := reader.Value(name, nil)
				require.True(t, ok, name)
				assert.GreaterOrEqual(t, value, 0.0, name)
			}
		}
		for _, name := range []string{
			"active_sessions", "tasks_waiting", "worker_threads", "tempdb_space", "blocked", "longest_block",
			"oldest_transaction", "process_memory", "os_memory", "os_pagefile", "buffer_cache_hit", "buffer_page_life",
			"memory", "memory_pending",
		} {
			values, ok := reader.MeasureSet(name, nil)
			require.True(t, ok, name)
			require.NotEmpty(t, values.Values, name)
			if name == "worker_threads" {
				require.Len(t, values.Values, 2)
				assert.Positive(t, values.Values[1], "worker thread utilization")
			}
			for _, v := range values.Values {
				assert.GreaterOrEqual(t, v, 0.0, name)
			}
		}
		for _, name := range []string{"master", "tempdb", "msdb", "model"} {
			_, ok := reader.StateSet("database_state", metrix.Labels{
				"database": name,
			})
			assert.True(t, ok, name)
		}
		reads, ok := reader.MeasureSet("database_io_operations", metrix.Labels{
			"database": "tempdb",
		})
		require.True(t, ok, "I/O of tempdb")
		require.NotEmpty(t, reads.Values)
		if i == 0 {
			assert.True(t, math.IsNaN(reads.Values[0]), "first read has no rate")
		} else {
			assert.GreaterOrEqual(t, reads.Values[0], 0.0)
		}
		reader.ForEachByName("wait_tasks", func(labels metrix.LabelView, value float64) {
			wait, _ := labels.Get("wait_type")
			category, _ := labels.Get("wait_category")
			assert.NotEmpty(t, wait)
			assert.Equal(t, waitcategory.Of(wait), category)
			assert.Positive(t, value)
		})
	}
	c.Cleanup(t.Context())
	assert.Nil(t, c.db)
}

// newServerCollector returns a collector for the server of the tests. It has not connected yet.
func newServerCollector(t *testing.T) *Collector {
	t.Helper()
	c := New()
	c.DSN = getDSN(t)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func openAdmin(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlserver", getDSN(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), query)
	require.NoError(t, err, query)
}

func createTestDatabase(t *testing.T, db *sql.DB, prefix string) string {
	t.Helper()
	name := fmt.Sprintf("nd_%s_%d", prefix, time.Now().UnixNano())
	mustExec(t, db, "CREATE DATABASE "+name)
	t.Cleanup(func() {
		_, err := db.Exec("DROP DATABASE " + name)
		assert.NoError(t, err)
	})
	return name
}

// createQueryStoreDatabase returns a database whose Query Store has recorded a query. The Functions about queries and
// plans need one, and a new server has none.
func createQueryStoreDatabase(t *testing.T, db *sql.DB) string {
	t.Helper()
	name := createTestDatabase(t, db, "querystore")
	mustExec(t, db, "ALTER DATABASE "+name+" SET QUERY_STORE = ON (QUERY_CAPTURE_MODE = ALL)")
	recorded := fmt.Sprintf(`
SELECT COUNT(*)
FROM %[1]s.sys.query_store_runtime_stats AS s
JOIN %[1]s.sys.query_store_plan AS p ON p.plan_id = s.plan_id`, name)
	// The first queries after the change are not recorded yet.
	require.Eventually(t, func() bool {
		var count int
		_, err := db.ExecContext(t.Context(), "EXEC "+name+".sys.sp_executesql N'SELECT COUNT(*) FROM sys.objects'")
		return err == nil && db.QueryRowContext(t.Context(), recorded).Scan(&count) == nil && count > 0
	}, 15*time.Second, 200*time.Millisecond, "Query Store recorded no query")
	return name
}
