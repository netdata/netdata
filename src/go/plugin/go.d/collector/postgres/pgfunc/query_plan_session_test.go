// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func targetRoleCalls(version int, widen bool, roleOID string) []planCall {
	return []planCall{
		{kind: "simple", sql: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
		{kind: "simple", sql: planClientEncodingSQL},
		{kind: "row", sql: planStartupSQL},
		{kind: "simple", sql: catalogSearchPathSQL},
		{kind: "row", sql: targetRoleSQL(version, widen), args: []string{roleOID}},
	}
}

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
				{kind: "query", sql: planSessionSQL, args: []string{"1000", "500", `"app", public`}},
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
				{kind: "query", sql: planSessionSQL, args: []string{"1000", "500", `"app", public`}},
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
			assert.Contains(t, resp.Columns, "totalCost")
			assert.NotContains(t, resp.Columns, "selfCost")
			assert.NotContains(t, resp.Columns, "selfCostPct")
			assert.Equal(t, "rowId", resp.DefaultSortColumn)
			assert.Contains(t, resp.Help, tc.wantHelp)
			assert.Contains(t, resp.Help, "unknown parameter values")
			assert.Contains(t, resp.Help, "For placeholders such as $1, PostgreSQL infers the type from the recorded SQL. "+
				"A different type in the original statement can change the comparison operator and whether PostgreSQL uses an index.")
			assert.Contains(t, resp.Help, `Database: shop. Recorded role: app. Planning role: netdata. search_path: "app", public.`)
			assert.Len(t, selectorOptions(t, resp), 2)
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

func TestFuncQueryPlan_SearchPath(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		startup []string
		setting []string
		role    string
		path    string
		source  string
		refusal string
	}{
		"vertical tab in PostgreSQL 16 identifier": {version: "160000", startup: []string{"$user\v,public", "default", "netdata"}, path: "$user\v,public", source: "server default"},
		"vertical tab after PostgreSQL 17 marker":  {version: "170000", startup: []string{"$user\v,public", "default", "netdata"}, path: "\"app\"\v,public", source: "server default"},
		"shared file":        {startup: []string{"public", "configuration file", "netdata"}, path: "public", source: "server configuration file"},
		"server argument":    {startup: []string{"public", "command line", "netdata"}, path: "public", source: "server command line"},
		"empty default":      {startup: []string{"", "default", "netdata"}, path: "(empty)", source: "server default"},
		"client override":    {startup: []string{"public", "client", "netdata"}, refusal: "Set search_path for the application role or database"},
		"unknown source":     {startup: []string{"public", "unknown", "netdata"}, refusal: "Set search_path for the application role or database"},
		"stale db setting":   {startup: []string{"public", "database", "netdata"}, refusal: "Set search_path for the application role or database"},
		"empty role setting": {startup: []string{"public", "user", "netdata"}, setting: []string{"", "role"}, path: "(empty)", source: "role"},
		"all roles":          {startup: []string{"public", "client", "netdata"}, setting: []string{"sales", "all roles"}, path: "sales", source: "all roles"},
		"role named $user":   {startup: []string{planTestStartupPath, "default", "netdata"}, role: "$user", refusal: "Set an explicit search_path"},
		"own $user role":     {startup: []string{planTestStartupPath, "default", "$user"}, role: "$user", path: planTestStartupPath, source: "server default"},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.startup, pt.conn.pathRow = tc.startup, tc.setting
			if tc.version != "" {
				pt.conn.version = tc.version
			}
			if tc.role != "" {
				pt.conn.roleRow[1] = tc.role
			}
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			if tc.refusal != "" {
				require.Equal(t, 400, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, tc.refusal)
				assert.Empty(t, resp.Data)
				assert.Equal(t, append(targetRoleCalls(170002, false, "10"), planCall{kind: "row", sql: searchPathSQL, args: []string{"10"}}), pt.conn.calls)
			} else {
				require.Equal(t, 200, resp.Status, resp.Message)
				assert.Contains(t, resp.Help, "search_path: "+tc.path+". Source: "+tc.source+".")
			}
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
			resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:[1]"}})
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
				{kind: "simple", sql: planClientEncodingSQL},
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
				{kind: "simple", sql: planClientEncodingSQL},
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
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.wantStatus == 504 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			allowed := !tc.beforeDial
			deps := pt.router.deps.(testDeps)
			deps.planAllowed = func() bool { return allowed }
			pt.router.deps = deps
			pt.conn.afterBegin = func(ctx context.Context) {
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
		})
	}
}

func TestFuncQueryPlan_SharedListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	deps := pt.router.deps.(testDeps)
	deps.usingMetrics = true // The listing borrowed metrics, but the live policy now allows a plan.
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

type planConnectionAttempts struct {
	testDeps
	listing, target int
}

func (d *planConnectionAttempts) Conn(context.Context) (*sql.Conn, bool, error) {
	d.listing++
	return nil, false, ErrNotReady
}

func (d *planConnectionAttempts) ConnectDatabase(context.Context, string) (PlanConn, error) {
	d.target++
	return nil, ErrNotReady
}

func TestFuncQueryPlan_RolePrivilege(t *testing.T) {
	const rowID = `[16384, 12, "-7", true]`
	const subject = "SELECT 12 AS role_check_subject"
	tests := []struct {
		name            string
		widen           bool
		previewDecision string
		previewReason   string
		targetRow       []string
		targetErr       error
		wantStatus      int
	}{
		{
			name: "safe widening stays allowed on target", widen: true,
			previewDecision: "allowed", targetRow: []string{"allowed", "app"}, wantStatus: 200,
		},
		{
			name:            "default permission revoked on target",
			previewDecision: "allowed", targetRow: []string{"denied", "app"}, wantStatus: 400,
		},
		{
			name: "widening allowed on listing and refused on target", widen: true,
			previewDecision: "allowed", targetRow: []string{"unsafe", "app"}, wantStatus: 503,
		},
		{
			name: "negative preview checks target and refuses", previewReason: reasonRolePrivilege,
			previewDecision: "denied", targetRow: []string{"denied", "app"}, wantStatus: 400,
		},
		{
			name: "negative preview checks target and can plan", previewReason: reasonRolePrivilege,
			previewDecision: "denied", targetRow: []string{"allowed", "renamed"}, wantStatus: 200,
		},
		{
			name: "unsafe preview checks target and can plan", widen: true, previewReason: reasonPlanAllRole,
			previewDecision: "unsafe", targetRow: []string{"allowed", "app"}, wantStatus: 200,
		},
		{
			name:            "role missing on target",
			previewDecision: "allowed", targetRow: []string{"missing", ""}, wantStatus: 400,
		},
		{
			name:            "unknown decision refuses",
			previewDecision: "allowed", targetRow: []string{"unexpected", "app"}, wantStatus: 503,
		},
		{
			name:            "allowed requires a role name",
			previewDecision: "allowed", targetRow: []string{"allowed", ""}, wantStatus: 503,
		},
		{
			name:            "malformed decision refuses",
			previewDecision: "allowed", targetRow: []string{"allowed"}, wantStatus: 503,
		},
		{
			name:            "role query error refuses",
			previewDecision: "allowed", targetErr: errors.New("role query result is ambiguous"), wantStatus: 503,
		},
	}
	for _, version := range []int{130016, 170002} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			parseKind := "parse"
			roleOption := "SET"
			if version < 160000 {
				parseKind = "query"
				roleOption = "MEMBER"
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					cfg := Config{}
					cfg.Functions.QueryPlan.PlanAllStatements = tc.widen
					row := shopStatement(rowID, subject)
					row.roleDecision = tc.previewDecision
					row.roleOID = new(12)
					setup := func() *planTest {
						pt := newPlanTest(t, cfg)
						pt.expectVersion("170002")
						pt.expectStatements(row)
						return pt
					}

					infoTest := setup()
					info := infoTest.handle(funcapi.RawMethodRequest{Info: true})
					require.Equal(t, 200, info.Status, info.Message)
					options := selectorOptions(t, info)
					require.Len(t, options, 1)
					assert.Equal(t, statementOptionID(rowID), options[0].ID)
					assert.Equal(t, tc.previewReason != "", options[0].Disabled)
					if tc.previewReason != "" {
						assert.Contains(t, options[0].Name, tc.previewReason)
					}
					assert.Empty(t, infoTest.databases)

					pt := setup()
					pt.conn.version = strconv.Itoa(version)
					pt.conn.roleRow, pt.conn.roleErr = tc.targetRow, tc.targetErr
					resp := pt.handle(funcapi.RawMethodRequest{
						Args: []string{"statement:" + statementOptionID(rowID)},
					})
					require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
					assert.Equal(t, []string{"shop"}, pt.databases)
					assert.Equal(t, []int{0}, pt.poolInUse)
					assert.True(t, pt.conn.closed)
					wantSetup := targetRoleCalls(version, tc.widen, "12")
					require.GreaterOrEqual(t, len(pt.conn.calls), len(wantSetup))
					beforeDecision := pt.conn.calls[:len(wantSetup)]
					assert.Equal(t, wantSetup, beforeDecision)
					assert.Contains(t, beforeDecision[len(beforeDecision)-1].sql,
						`pg_catalog.pg_has_role(s."roleOID", m.effective_oid, '`+roleOption+`')`)
					for _, call := range beforeDecision {
						assert.NotEqual(t, "parse", call.kind)
						assert.NotContains(t, call.sql, "role_check_subject")
						for _, arg := range call.args {
							assert.NotContains(t, arg, "role_check_subject")
						}
					}
					if tc.wantStatus == 200 {
						assert.Contains(t, pt.conn.calls[len(wantSetup):],
							planCall{kind: parseKind, sql: "PREPARE netdata_query_plan AS " + subject})
						assert.Contains(t, resp.Help, `search_path: "`+tc.targetRow[1]+`", public.`)
						assert.Equal(t, []funcapi.ParamOption{{
							ID:      statementOptionID(rowID),
							Name:    "shop · " + tc.targetRow[1] + " · " + subject,
							Default: true,
						}}, selectorOptions(t, resp))
					} else {
						assert.Len(t, pt.conn.calls, len(wantSetup), "no operations follow a target role refusal")
						assert.Empty(t, resp.Data)
					}
				})
			}
		})
	}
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
	stmt := &planStatement{
		text:     "SELECT 1",
		database: "shop",
		roleName: "app",
	}

	help := planHelp(170002, stmt, "monitor", planSearchPath{value: `"app", public`, source: "role"}, `["pg_catalog","app","public"]`, plan)
	assert.Contains(t, help, `search_path: "app", public. Source: role. Effective schemas: ["pg_catalog","app","public"].`)
	assert.Contains(t, help, "Planner settings that differ from their defaults: enable_seqscan = off, work_mem = 64MB.")
}

func TestReplaceUserInSearchPath(t *testing.T) {
	tests := map[string]struct {
		path string
		role string
		want string
	}{
		"default path":            {path: `"$user", public`, role: "app", want: `"app", public`},
		"unquoted user":           {path: `$user,public`, role: "app", want: `"app",public`},
		"unquoted upper user":     {path: `$USER, public`, role: "app", want: `"app", public`},
		"quoted upper is literal": {path: `"$USER", public`, role: "app", want: `"$USER", public`},
		"role needing quote":      {path: `"$user", public`, role: `My "Role"`, want: `"My ""Role""", public`},
		"comma in a schema":       {path: `"a,b", "$user"`, role: "app", want: `"a,b", "app"`},
		"no user element":         {path: `sales, public`, role: "app", want: `sales, public`},
		"quote in unquoted name":  {path: `a"b,$USER`, role: "app", want: `a"b,"app"`},
		"doubled quote and comma": {path: `"a"",b",$user`, role: "app", want: `"a"",b","app"`},
		"unicode identifiers":     {path: "\u00a0$user,$uſer", role: "app", want: "\u00a0$user,$uſer"},
		"empty path":              {path: ``, role: "app", want: ``},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := replaceUserInSearchPath(tc.path, tc.role, "netdata", pgVersion17)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
