// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_Routes(t *testing.T) {
	joinText := strings.TrimSuffix(*stmtJoin.text, ";")
	tests := map[string]struct {
		version   string
		fixture   string
		params    string
		wantCalls []planCall
		wantHelp  string
	}{
		"PostgreSQL 16+ parses PREPARE, then explains with GENERIC_PLAN": {
			version: "170002",
			fixture: "pg17_generic_join.json",
			wantCalls: append(targetRoleCalls(170002, false, "10"), []planCall{
				{kind: "row", sql: searchPathSQL, args: []string{"10"}},
				{kind: "query", sql: planTransactionSettingsSQL, args: []string{"1000", "500", `"app", public`}},
				{kind: "row", sql: effectiveSchemasSQL},
				{kind: "parse", sql: "PREPARE netdata_query_plan AS " + joinText},
				{kind: "simple", sql: "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) " + joinText},
				{kind: "simple", sql: "ROLLBACK"},
			}...),
			wantHelp: "Planned with EXPLAIN (GENERIC_PLAN) on PostgreSQL 17.",
		},
		"PostgreSQL 12-15 prepare the statement and explain EXECUTE with NULL arguments": {
			version: "130016",
			fixture: "pg13_prepare_join.json",
			params:  "2",
			wantCalls: append(targetRoleCalls(130016, false, "10"), []planCall{
				{kind: "row", sql: searchPathSQL, args: []string{"10"}},
				{kind: "query", sql: planTransactionSettingsSQL, args: []string{"1000", "500", `"app", public`}},
				{kind: "row", sql: effectiveSchemasSQL},
				{kind: "query", sql: "PREPARE netdata_query_plan AS " + joinText},
				{kind: "query", sql: preparedParamsSQL, args: []string{"netdata_query_plan"}},
				{kind: "query", sql: "EXPLAIN (FORMAT JSON, VERBOSE, SETTINGS) EXECUTE netdata_query_plan(NULL, NULL)"},
				{kind: "simple", sql: "DEALLOCATE netdata_query_plan"},
				{kind: "simple", sql: "ROLLBACK"},
			}...),
			wantHelp: "Planned with PREPARE with plan_cache_mode = force_generic_plan on PostgreSQL 13.",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.plan, pt.conn.params = readPlanFixture(t, tc.fixture), tc.params
			pt.conn.version = tc.version
			listingVersion := "130016"
			if tc.version == "130016" {
				listingVersion = "170002"
			}
			pt.expectVersion(listingVersion)
			pt.expectStatements(stmtUpdate, stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, tc.wantCalls, pt.conn.calls)
			assert.True(t, pt.conn.closed)
			assert.Equal(t, []string{"shop"}, pt.databases)
			assert.Equal(t, []int{0}, pt.poolInUse, "the pool connection is released before the plan connection opens")

			assert.Len(t, resp.Data, len(joinPlanRows))
			assert.Contains(t, resp.Columns, "Est. Total Cost")
			assert.Contains(t, resp.Columns, "Self Cost")
			assert.Contains(t, resp.Columns, "Cost %")
			assert.Equal(t, "Order", resp.DefaultSortColumn)
			assert.Contains(t, resp.Help, tc.wantHelp)
			assert.Contains(t, resp.Help, "unknown parameter values")
			// The help leads with the statement: the dashboard shows the start of a long text.
			assert.Regexp(t, `^Statement: `+regexp.QuoteMeta(*stmtJoin.text)+`\n\nEstimated generic plan .* `+
				`Plan Changes events name this plan by its fingerprint, [0-9a-f]{16}\.\n`, resp.Help)
			assert.Contains(t, resp.Help, "For placeholders such as $1, PostgreSQL infers the type from the recorded SQL. "+
				"A different type in the original statement can change the comparison operator and whether PostgreSQL uses an index.")
			assert.Contains(t, resp.Help, `Database: shop. Recorded role: app. Planning role: netdata. search_path: "app", public.`)
			// The data change can never show a plan.
			assert.Len(t, selectorOptions(t, resp), 1)
		})
	}
}

func TestFuncQueryPlan_CleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		version, lastSQL string
		err              error
		status           int
	}{
		{"150000", "DEALLOCATE netdata_query_plan", errors.New("deallocation failed"), 500},
		{"150000", "DEALLOCATE netdata_query_plan", context.Canceled, 499},
		{"170000", "ROLLBACK", context.DeadlineExceeded, 504},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.version = tc.version
			pt.conn.fail = map[string]error{tc.lastSQL: tc.err}
			pt.expectVersion(tc.version)
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Empty(t, resp.Data)
			assert.Equal(t, tc.lastSQL, pt.conn.calls[len(pt.conn.calls)-1].sql)
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_DatabaseStartupName(t *testing.T) {
	const latin1 = "caf\xe9"
	for _, tc := range []struct {
		name, listing, startup, target, targetStartup, wantLabel string
	}{
		{"same name rendered in different encodings", "café", latin1, latin1, latin1, "café"},
		{"name only legible on target", latin1, latin1, "café", latin1, "café"},
		{"database renamed with the same OID", "café", latin1, "newname", "newname", "newname"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			statement := shopStatement("[1]", "SELECT 1")
			statement.database = &tc.listing
			statement.startupName = []byte(tc.startup)
			pt.expectRankedRead(500).WillReturnRows(statementRows(statement))
			pt.mock.ExpectRollback()
			pt.conn.database = []string{tc.target, "16384", hex.EncodeToString([]byte(tc.targetStartup))}
			resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + statementOptionID("[1]")}})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, []string{tc.startup}, pt.databases)
			assert.Contains(t, resp.Help, "Database: "+tc.wantLabel+".")
			assert.Contains(t, selectorOptions(t, resp)[0].Name, tc.wantLabel+" · app")
		})
	}
}

func TestFuncQueryPlan_TargetDatabaseMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, version, database string
		widen                   bool
	}{
		{"legacy route", "120000", "warehouse", false},
		{"legacy route after database recreation", "150000", "shop", true},
		{"native route after database recreation", "160000", "shop", false},
		{"native route with widening", "170000", "warehouse", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			cfg.Functions.QueryPlan.PlanAllStatements = tc.widen
			pt := newPlanTest(t, cfg)
			pt.expectVersion(tc.version)
			pt.expectStatements(stmtJoin)
			pt.conn.version = tc.version
			pt.conn.database = []string{tc.database, "20000", hex.EncodeToString([]byte(tc.database))}

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, `"shop" (OID 16384)`)
			assert.Contains(t, resp.Message, strconv.Quote(tc.database)+" (OID 20000)")
			assert.Empty(t, resp.Data)
			assert.Equal(t, []planCall{
				{kind: "simple", sql: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
				{kind: "simple", sql: utf8ClientEncodingSQL},
				{kind: "row", sql: planStartupSQL},
			}, pt.conn.calls)
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_TargetDatabaseReadError(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{sql.ErrNoRows, 503},
		{context.Canceled, 499},
		{context.DeadlineExceeded, 504},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			pt.conn.fail = map[string]error{planStartupSQL: tc.err}
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			if tc.status == 503 {
				assert.Contains(t, resp.Message, `"shop"`)
				assert.Contains(t, resp.Message, "16384")
			}
			assert.Equal(t, []planCall{
				{kind: "simple", sql: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
				{kind: "simple", sql: utf8ClientEncodingSQL},
				{kind: "row", sql: planStartupSQL},
			}, pt.conn.calls)
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_MetricsPriority(t *testing.T) {
	for _, tc := range []struct {
		name       string
		beforeDial bool
		wantStatus int
	}{
		{"sharing before dial", true, 503},
		{"sharing during BEGIN", false, 503},
		{"canceled during BEGIN", false, 499},
		{"deadline during BEGIN", false, 504},
	} {
		run := func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			allowed := !tc.beforeDial
			deps := pt.router.deps.(testDeps)
			deps.planAllowed = func() bool { return allowed }
			pt.router.deps = deps
			pt.conn.afterBegin = func(ctx context.Context) {
				require.NoError(t, ctx.Err())
				allowed = false
				switch tc.wantStatus {
				case 499:
					cancel()
				case 504:
					<-ctx.Done()
				}
			}
			resp := pt.router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: queryPlanMethodID})
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			if tc.wantStatus == 503 {
				assert.Contains(t, resp.Message, "metrics")
			}
			if tc.beforeDial {
				assert.Empty(t, pt.databases)
				return
			}
			require.Len(t, pt.conn.calls, 1)
			assert.True(t, strings.HasPrefix(pt.conn.calls[0].sql, "BEGIN "))
			assert.True(t, pt.conn.closed)
		}
		t.Run(tc.name, func(t *testing.T) {
			// Let the deadline expire while BEGIN waits, even on a slow statement listing.
			synctest.Test(t, run)
		})
	}
}

func TestFuncQueryPlan_SharedListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	deps := pt.router.deps.(testDeps)
	deps.sharedMetricsConn = true // The listing borrowed metrics, but the live policy now allows a plan.
	pt.router.deps = deps
	for _, tc := range []struct {
		req    funcapi.RawMethodRequest
		status int
	}{
		{funcapi.RawMethodRequest{Info: true}, 200},
		{funcapi.RawMethodRequest{Args: []string{"statement:" + statementOptionID(stmtUpdate.rowID)}}, 400},
		{funcapi.RawMethodRequest{}, 503},
	} {
		pt.expectVersion("170002")
		pt.expectStatements(stmtJoin, stmtUpdate)
		resp := pt.handle(tc.req)
		require.Equal(t, tc.status, resp.Status, resp.Message)
		assert.Empty(t, pt.databases)
		assert.Zero(t, pt.db.Stats().InUse)
	}
}

func TestFuncQueryPlan_TargetBelowMinimum(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.conn.version = "110022"
	pt.expectStatements(stmtJoin)
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 503, resp.Status, resp.Message)
	require.Contains(t, resp.Message, "PostgreSQL 11")
	require.Len(t, pt.conn.calls, 3)
	require.True(t, pt.conn.closed)
}

func TestFuncQueryPlan_RewrittenRowLock(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements(shopStatement("view-id", "SELECT id FROM reserved_orders"))
	pt.conn.plan = `[{"Plan":{"Node Type":"Limit","Plans":[{"Node Type":"LockRows"}]}}]`
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 400, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "locks rows")
	assert.Empty(t, resp.Data)
}

func TestFuncQueryPlan_PartitionPruning(t *testing.T) {
	const pruned = `{"Node Type":"Append","Subplans Removed":2}`
	for name, tc := range map[string]struct {
		version string
		root    string
		refused bool
	}{
		"legacy append":              {version: "120000", root: pruned, refused: true},
		"nested legacy merge append": {version: "150000", root: `{"Node Type":"Sort","Plans":[{"Node Type":"Merge Append","Subplans Removed":1},{"Node Type":"Append","Subplans Removed":0}]}`, refused: true},
		"zero removed":               {version: "150000", root: `{"Node Type":"Append","Subplans Removed":0}`},
		"no count":                   {version: "150000", root: `{"Node Type":"Merge Append"}`},
		"another node type":          {version: "150000", root: `{"Node Type":"Custom Scan","Subplans Removed":1}`},
		"native route":               {version: "160000", root: pruned},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.version, pt.conn.params = tc.version, "1"
			pt.conn.plan = `[{"Plan":` + tc.root + `}]`
			pt.expectVersion("170002")
			pt.expectStatements(shopStatement("partition-id", "SELECT id FROM readings WHERE id = $1"))
			resp := pt.handle(funcapi.RawMethodRequest{})
			if tc.refused {
				require.Equal(t, 400, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, "omitted partition scans")
				assert.Contains(t, resp.Message, "complete generic plan")
				assert.Nil(t, resp.Data)
			} else {
				require.Equal(t, 200, resp.Status, resp.Message)
				assert.NotEmpty(t, resp.Data)
			}
		})
	}
}

func TestFuncQueryPlan_LegacyNullDomain(t *testing.T) {
	for _, code := range []string{"23502", "23514"} {
		t.Run(code, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("130016")
			pt.conn.version, pt.conn.params = "130016", "1"
			pt.conn.fail = map[string]error{"EXPLAIN": &pgconn.PgError{Code: code, SchemaName: "app", DataTypeName: "order_id", Message: "domain constraint violation"}}
			pt.expectStatements(shopStatement("domain-id", "SELECT $1::app.order_id"))
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "NULL")
			assert.Empty(t, resp.Data)
		})
	}
}

func TestFuncQueryPlan_LegacyConstraintWithoutDomain(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("130016")
	pt.conn.version, pt.conn.params = "130016", "2"
	pt.conn.fail = map[string]error{"EXPLAIN": &pgconn.PgError{Code: "23514", Message: "application constraint"}}
	pt.expectStatements(stmtJoin)
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "application constraint")
	assert.NotContains(t, resp.Message, "NULL parameter")
}

func TestFuncQueryPlan_FinalConnectionAttempt(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		last             error
		status           int
	}{
		{"authentication", "authentication failed", &pgconn.PgError{Code: "28P01", Message: "authentication failed"}, 500},
		{"postgres cancellation", "canceled by database", &pgconn.PgError{Code: "57014", Message: "canceled by database"}, 504},
		{"endpoint timeout", "query timed out", context.DeadlineExceeded, 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			config, err := pgconn.ParseConfig("host=127.0.0.1,127.0.0.2 port=5432 sslmode=disable user=monitor dbname=shop")
			require.NoError(t, err)
			var attempts int
			config.DialFunc = func(context.Context, string, string) (net.Conn, error) {
				attempts++
				if attempts == 1 {
					return nil, &pgconn.PgError{Code: "53300", Message: "connection limit"}
				}
				return nil, tc.last
			}
			_, pt.connectErr = pgconn.ConnectConfig(t.Context(), config)
			require.Error(t, pt.connectErr)
			require.Equal(t, 2, attempts)
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.diagnostic)
			if tc.status == 500 {
				assert.Contains(t, resp.Message, "127.0.0.1")
				assert.Contains(t, resp.Message, "127.0.0.2")
			}
		})
	}
}

func TestPlanHelp_Settings(t *testing.T) {
	plan, err := explain.ParseJSON([]byte(`[{"Plan":{"Node Type":"Result"},"Settings":{
		"work_mem":"64MB","plan_cache_mode":"force_generic_plan","search_path":"app, public","enable_seqscan":"off"
	}}]`))
	require.NoError(t, err)
	stmt := &viewStatement{
		text:     "SELECT 1",
		database: "shop",
		roleName: "app",
	}

	generic := &genericPlan{
		plan:    plan,
		startup: targetStartup{version: 170002, planningRole: "monitor"},
		path:    searchPathSetting{value: `"app", public`, source: "role"},
		schemas: `["pg_catalog","app","public"]`,
	}
	help := generic.help(stmt)
	assert.Contains(t, help, `search_path: "app", public. Source: role. Effective schemas: ["pg_catalog","app","public"].`)
	assert.Contains(t, help, "Planner settings that differ from their defaults: enable_seqscan = off, work_mem = 64MB.")
}

func TestFuncQueryPlan_Errors(t *testing.T) {
	tests := map[string]struct {
		connectErr error
		fail       map[string]error
		plan       string // EXPLAIN output fixture
		wantStatus int
		wantMsg    string
	}{
		"connection refused": {
			connectErr: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "42501",
				Message:  `permission denied for database "shop"`,
			},
			wantStatus: 500,
			wantMsg:    `failed to connect to database "shop": FATAL: permission denied for database "shop"`,
		},
		"target connection canceled": {
			connectErr: context.Canceled,
			wantStatus: 499,
			wantMsg:    "query canceled",
		},
		"target connection deadline": {
			connectErr: context.DeadlineExceeded,
			wantStatus: 504,
			wantMsg:    "query timed out",
		},
		"connection limit": {
			connectErr: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "53300",
				Message:  `too many connections for role "netdata"`,
			},
			wantStatus: 503,
			wantMsg:    `refused a connection to database "shop" because of a connection limit`,
		},
		"connection limit at begin": {
			fail:       map[string]error{"BEGIN": &pgconn.PgError{Code: "53300"}},
			wantStatus: 503,
			wantMsg:    `refused a connection to database "shop" because of a connection limit`,
		},
		"several statements": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "42601",
				Message: "cannot insert multiple commands into a prepared statement",
			}},
			wantStatus: 400,
			wantMsg:    "cannot insert multiple commands into a prepared statement",
		},
		"placeholder for a typed constant": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "42601",
				Message: `syntax error at or near "$1"`,
			}},
			wantStatus: 400,
			wantMsg: "the statistics view recorded $1 in place of a constant, and PostgreSQL accepts no placeholder " +
				"there, as in interval '7 days'",
		},
		"placeholder of unknown type": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "42P18",
				Message: "could not determine data type of parameter $2",
			}},
			wantStatus: 400,
			// The view records an application's own parameters too, so the message does not name the origin.
			wantMsg: "PostgreSQL cannot tell the type of $2 from the recorded text, which keeps neither the values " +
				"nor the parameter types of the executions",
		},
		"missing privilege": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "42501",
				Message: "permission denied for table orders",
			}},
			wantStatus: 400,
			wantMsg:    "permission denied for table orders",
		},
		"encoding error on the target": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "22P05",
				Message: "character has no equivalent in the target encoding",
			}},
			wantStatus: 500,
			wantMsg:    "character has no equivalent in the target encoding",
		},
		"locked table": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "55P03",
				Message: `canceling statement due to lock timeout`,
			}},
			wantStatus: 503,
			wantMsg:    "locked",
		},
		"statement timeout": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "57014",
				Message: "canceling statement due to statement timeout",
			}},
			wantStatus: 504,
			wantMsg:    "canceling statement due to statement timeout",
		},
		"data-modifying plan": {
			plan:       "pg17_update.json",
			wantStatus: 400,
			wantMsg:    reasonModifiesData,
		},
		"server error": {
			fail: map[string]error{"BEGIN": &pgconn.PgError{
				Code:    "XX000",
				Message: "internal error",
			}},
			wantStatus: 500,
			wantMsg:    "failed to start a read-only transaction",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.fail, pt.connectErr = tc.fail, tc.connectErr
			if tc.plan != "" {
				pt.conn.plan = readPlanFixture(t, tc.plan)
			}
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Equal(t, tc.connectErr == nil, pt.conn.closed, "an opened plan connection is closed")
		})
	}
}
