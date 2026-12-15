// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
			_, err := db.ExecContext(context.Background(), "ALTER DATABASE "+quoted+" SET ONLINE; DROP DATABASE "+quoted)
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
				if row[index["database"]] != online {
					continue
				}
				for _, marker := range []string{"first_query", "second_query"} {
					if strings.Contains(row[index["query"]].(string), marker) {
						got[marker] = row[index["calls"]].(int64)
						first, last := row[index["firstExecution"]].(int64), row[index["lastExecution"]].(int64)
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
