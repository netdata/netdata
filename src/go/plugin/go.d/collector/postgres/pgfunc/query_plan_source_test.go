// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_RefreshListingVersion(t *testing.T) {
	pt := newPlanTest(t, Config{})
	req := funcapi.RawMethodRequest{Info: true}
	pt.expectVersion("110022")
	pt.mock.ExpectRollback()
	require.Equal(t, 503, pt.handle(req).Status)
	pt.expectVersion("170002")
	pt.expectStatements(stmtJoin)
	resp := pt.handle(req)
	require.Equal(t, 200, resp.Status, resp.Message)
}

func TestFuncQueryPlan_RefusesSQLASCIIListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectListingSettings("170002", "SQL_ASCII")
	pt.mock.ExpectRollback()
	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "SQL_ASCII")
	assert.Empty(t, pt.databases)
}

func TestFuncQueryPlan_RefusesUnsupportedRecordedEncoding(t *testing.T) {
	for _, encoding := range []string{"SQL_ASCII", "LATIN1"} {
		t.Run(encoding, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
			pt.mock.ExpectQuery(`pg_stat_monitor\.pgsm_query_max_len`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
			statement := shopStatement("[1]", "")
			statement.text = nil
			statement.sourceBytes = 50
			statement.unsupportedEncoding = &encoding
			statement.previewOnly = nil
			pt.expectRankedRead(500).WillReturnRows(statementRows(statement))
			pt.mock.ExpectRollback()
			resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:[1]"}})
			require.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, encoding)
			assert.Empty(t, pt.databases)
		})
	}
}

func TestFuncQueryPlan_ListingSetupError(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.mock.ExpectBegin()
	pt.mock.ExpectExec(statsReadSearchPathPattern).WillReturnError(errors.New("search path setup failed"))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "search path setup failed")
	assert.Zero(t, pt.db.Stats().InUse)
}

func TestFuncQueryPlan_ProviderLockErrors(t *testing.T) {
	for _, tc := range []struct {
		code, reason string
		status       int
		message      string
	}{
		{"57014", "canceling statement due to statement timeout", 504, "canceling statement due to statement timeout"},
		{"55P03", "canceling statement due to lock timeout", 503, "Retry after extension maintenance"},
		{"55000", "lock prerequisite failed", 500, "lock prerequisite failed"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectProvider(pgssSource, planProviderExtensionOID, planProviderViewOID, true, "1.11")
			pt.mock.ExpectExec("^LOCK TABLE ").WillReturnError(&pgconn.PgError{Code: tc.code, Message: tc.reason})
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{Info: true})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.message)
			assert.Empty(t, pt.databases)
			assert.Zero(t, pt.db.Stats().InUse)
		})
	}
}

func TestFuncQueryPlan_Unavailable(t *testing.T) {
	tests := map[string]struct {
		cfg      Config
		notReady bool
		prepare  func(pt *planTest)
		wantMsg  string
	}{
		"collector initializing": {
			notReady: true,
			prepare:  func(*planTest) {},
			wantMsg:  "still initializing",
		},
		"PostgreSQL 11": {
			prepare: func(pt *planTest) {
				pt.expectVersion("110022")
				pt.mock.ExpectRollback()
			},
			wantMsg: "PostgreSQL 12 or later; this server runs PostgreSQL 11",
		},
		"no statistics extension": {
			prepare: func(pt *planTest) {
				pt.expectVersion("170002")
				pt.expectProvider(queryStatsSource{}, 0, 0, false, "")
				pt.mock.ExpectRollback()
			},
			wantMsg: "No query statistics extension",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, tc.cfg)
			tc.prepare(pt)
			if tc.notReady {
				pt.router = NewRouter(testDeps{}, pt.router.cfg)
			}

			resp := pt.handle(funcapi.RawMethodRequest{
				Info: true,
			})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
		})
	}
}

func TestFuncQueryPlan_RefusesUnverifiedProvider(t *testing.T) {
	type providerState struct {
		extensionOID, viewOID int
		selectable            bool
	}
	tests := []struct {
		name      string
		beforeOID int
		beforeACL bool
		recheck   *providerState
		wantMsg   string
	}{
		{
			name: "missing extension membership", beforeOID: 0,
			wantMsg: "to be a member view of the pg_stat_statements extension",
		},
		{
			name: "view-level SELECT denied", beforeOID: planProviderViewOID,
			wantMsg: "requires view-level SELECT",
		},
		{
			name: "membership lost before lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID, 0, false},
			wantMsg: "changed during discovery",
		},
		{
			name: "different view OID after lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID, planProviderViewOID + 1, true},
			wantMsg: "changed during discovery",
		},
		{
			name: "different extension OID after lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID + 1, planProviderViewOID, true},
			wantMsg: "changed during discovery",
		},
		{
			name: "view-level SELECT revoked before lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID, planProviderViewOID, false},
			wantMsg: "requires view-level SELECT",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectProvider(pgssSource, planProviderExtensionOID, tc.beforeOID, tc.beforeACL, "1.11")
			if tc.recheck != nil {
				pt.expectProviderLock(pgssSource)
				pt.expectProvider(pgssSource, tc.recheck.extensionOID, tc.recheck.viewOID, tc.recheck.selectable, "1.11")
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
			assert.Empty(t, pt.databases, "refusing the source prevents a target dial")
			assert.Zero(t, pt.db.Stats().InUse, "refusing the source returns the pool connection")
		})
	}
}

func TestFuncQueryPlan_ListsNoStatementsFromVerifiedProvider(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements()

	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Empty(t, selectorOptions(t, resp))
	assert.Empty(t, pt.databases)
	assert.Zero(t, pt.db.Stats().InUse)
}

func TestFuncQueryPlan_RefusesProviderInvalidAtStatementRead(t *testing.T) {
	const id = `[5, 10, "1", true]`
	for _, tc := range []struct {
		name    string
		err     *pgconn.PgError
		message string
	}{
		{"verification failed", nil, "extension membership"},
		{"SELECT revoked", &pgconn.PgError{Code: "42501", Message: "permission denied for view pg_stat_statements"}, "view-level SELECT"},
		{"provider unavailable", &pgconn.PgError{Code: "55000", Message: "statistics are unavailable during maintenance"}, "is unavailable"},
		{"invalid encoding", &pgconn.PgError{Code: "22021", Message: `invalid byte sequence for encoding "UTF8": 0xff`}, "character encoding error (SQLSTATE 22021)"},
		{"untranslatable character", &pgconn.PgError{Code: "22P05", Message: `character has no equivalent in encoding "LATIN1"`}, "character encoding error (SQLSTATE 22P05)"},
	} {
		for _, route := range []string{"listing", "by-ID"} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				pt := newPlanTest(t, Config{})
				pt.expectVersion("170002")

				var req funcapi.RawMethodRequest
				var read *sqlmock.ExpectedQuery
				if route == "by-ID" {
					pt.expectStatementList(stmtJoin)
					req.Args = []string{"statement:" + statementOptionID(id)}
					read = pt.expectFullRead(id)
				} else {
					pt.expectVerifiedProvider(pgssSource, pgssColumns111)
					req.Info = true
					read = pt.expectRankedRead(500)
				}
				if tc.err != nil {
					read.WillReturnError(tc.err)
				} else {
					read.WillReturnRows(emptyStatementRows(false)).RowsWillBeClosed()
				}
				pt.mock.ExpectRollback()

				resp := pt.handle(req)
				require.Equal(t, 503, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
				assert.Contains(t, resp.Message, tc.message)
				if tc.err != nil {
					assert.Contains(t, resp.Message, tc.err.Message)
				} else {
					assert.Contains(t, resp.Message, "view-level SELECT")
					assert.Contains(t, resp.Message, "retry")
				}
				assert.Empty(t, resp.RequiredParams)
				assert.Empty(t, resp.Data)
				assert.Empty(t, pt.databases, "a refused read prevents a target dial")
				assert.Zero(t, pt.db.Stats().InUse)
			})
		}
	}
}

func TestFuncQueryPlan_InterruptionDuringStatisticsRead(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()

	source := statementSource{view: statsViewIdentity{queryStatsSource: pgssSource}}
	err := &pgconn.PgError{Code: "22021", Message: "invalid byte sequence"}
	for _, tc := range []struct {
		ctx    context.Context
		status int
	}{
		{canceled, 499},
		{expired, 504},
	} {
		resp := source.readError(tc.ctx, (Config{}).queryPlanTimeout(), err, "listing statements")
		assert.Equal(t, tc.status, resp.Status, resp.Message)
	}
}

func TestFuncQueryPlan_DiscoversProviderIndependentlyOfTopQueries(t *testing.T) {
	pt := newPlanTest(t, Config{})
	expectStatsSource(pt.mock, pgssSource)
	expectViewColumns(pt.mock, pgssSource, pgssColumns111)

	params, err := pt.router.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	require.NotEmpty(t, params, "Top Queries has populated the provider and column cache")

	// The catalog now reports a preferred provider whose view cannot be verified.
	for _, info := range []bool{true, false} {
		pt.expectVersion("170002")
		pt.expectProvider(pgsmSource, planProviderExtensionOID, 0, false, "2.4")
		pt.mock.ExpectRollback()

		resp := pt.handle(funcapi.RawMethodRequest{Info: info})
		require.Equal(t, 503, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, `"public"."pg_stat_monitor"`)
		assert.Empty(t, pt.databases)
		assert.Zero(t, pt.db.Stats().InUse)
	}
}

func TestFuncQueryPlan_UnsupportedPgStatMonitor(t *testing.T) {
	for _, version := range []string{"1.1", "2.3", "unknown"} {
		for _, widen := range []bool{false, true} {
			for name, req := range map[string]funcapi.RawMethodRequest{
				"info": {Info: true}, "automatic": {}, "by ID": {Args: []string{"statement:[1]"}},
			} {
				t.Run(version+"/widen="+strconv.FormatBool(widen)+"/"+name, func(t *testing.T) {
					cfg := Config{}
					cfg.Functions.QueryPlan.PlanAllStatements = widen
					pt := newPlanTest(t, cfg)
					pt.expectVersion("170002")
					pt.expectProvider(pgsmSource, planProviderExtensionOID, planProviderViewOID, true, version)
					pt.expectProviderLock(pgsmSource)
					pt.expectProvider(pgsmSource, planProviderExtensionOID, planProviderViewOID, true, version)
					pt.mock.ExpectRollback()

					resp := pt.handle(req)
					require.Equal(t, 503, resp.Status, resp.Message)
					assert.Contains(t, resp.Message, "pg_stat_monitor 2.4")
					assert.Contains(t, resp.Message, version)
					assert.Empty(t, pt.databases)
				})
			}
		}
	}
}

func TestFuncQueryPlan_PgStatMonitorProvenance(t *testing.T) {
	const id = `[5, 10, "7", true, "client", "127.0.0.1"]`
	const classifiedRows = `FROM "public"\."pg_stat_monitor" s WHERE s\.cmd_type OPERATOR\(pg_catalog\.<>\) 0 GROUP BY`
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`pg_stat_monitor\.pgsm_query_max_len`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
	pt.expectStatementRead(classifiedRows + `.*ORDER BY q\."totalTime"`).WillReturnRows(emptyStatementRows(true))
	pt.expectStatementRead(classifiedRows+`.*`+planStatementIDsFilter, []string{id}).WillReturnRows(emptyStatementRows(true))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + id}})
	require.Equal(t, 404, resp.Status, resp.Message)
	assert.Empty(t, pt.databases)
}

func TestFuncQueryPlan_PgStatMonitorMissingIdentityColumn(t *testing.T) {
	for _, column := range []string{"dbid", "queryid", "cmd_type"} {
		t.Run(column, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			view := maps.Clone(pgsmColumns24)
			delete(view, column)
			pt.expectVerifiedProvider(pgsmSource, view)
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{Info: true})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, column)
			assert.Empty(t, pt.databases)
		})
	}
}

func TestFuncQueryPlan_PgStatMonitorTruncation(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	// current_setting() would answer "1kB" for a byte setting; pg_settings keeps the number of bytes.
	pt.mock.ExpectQuery(`SELECT setting FROM pg_catalog\.pg_settings WHERE name = 'pg_stat_monitor\.pgsm_query_max_len'`).
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("40"))
	// A text of the given length in bytes.
	text := func(n int) string { return "SELECT " + strings.Repeat("x", n-len("SELECT ")) }
	pt.expectRankedRead(500).WillReturnRows(statementRows(
		shopStatement("[1]", text(40)), // at the limit
		shopStatement("[2]", text(37)), // cut before a 4-byte character
		shopStatement("[3]", text(36)), // shorter than any cut text
		shopStatement("[4]", text(21)),
	))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})
	require.Equal(t, 200, resp.Status, resp.Message)

	var truncated []bool
	for _, opt := range selectorOptions(t, resp) {
		truncated = append(truncated, strings.Contains(opt.Name, reasonTruncated))
	}
	assert.Equal(t, []bool{true, true, false, false}, truncated)
}

func TestFuncQueryPlan_PgStatMonitorUnreadableLimit(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`pg_settings`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("2kB"))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})
	require.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "pg_stat_monitor.pgsm_query_max_len")
}

func TestStatementSourceCheck_RefusalText(t *testing.T) {
	tests := map[string]struct {
		text        string
		previewOnly bool
		want        string
	}{
		"explainable read":      {text: "SELECT 1", want: ""},
		"unreadable text":       {text: "SELECT 'unterminated", want: reasonUnreadable},
		"unidentified commands": {text: "WITH 1 SELECT 1", want: reasonStructure},
		"several statements":    {text: "SELECT 1; SELECT 2", want: reasonMultiple},
		"data modification":     {text: "UPDATE t SET a = 1", want: reasonModifiesData},
		"row locks":             {text: "SELECT * FROM t FOR UPDATE", want: reasonLocksRows},
		"table creation":        {text: "SELECT * INTO new_t FROM t", want: reasonCreatesTable},
		"not a read":            {text: "VACUUM t", want: reasonNotRead},
		"preview modification":  {text: "UPDATE t SET a = 1 ", previewOnly: true, want: reasonModifiesData},
		"preview read":          {text: "SELECT ", previewOnly: true, want: ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			stmt := planStatement{text: tc.text, previewOnly: tc.previewOnly, roleOID: 10}
			require.NoError(t, (&statementSource{}).check(context.Background(), &stmt))
			assert.Equal(t, tc.want, stmt.refusal)
		})
	}
}
