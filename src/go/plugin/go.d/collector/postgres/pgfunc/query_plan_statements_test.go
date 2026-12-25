// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_RefusesUnsupportedRecordedEncoding(t *testing.T) {
	for _, encoding := range []string{"SQL_ASCII", "LATIN1"} {
		t.Run(encoding, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectPgsmProvider()
			statement := shopStatement("[1]", "")
			statement.text = nil
			statement.sourceBytes = 50
			statement.unsupportedEncoding = &encoding
			statement.previewOnly = nil
			pt.expectRankedRead(500).WillReturnRows(statementRows(statement))
			pt.mock.ExpectRollback()
			resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + statementOptionID("[1]")}})
			require.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, encoding)
			assert.Empty(t, pt.databases)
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
				pt.expectProvider(statsView{}, 0, 0, false, "")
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

// The answer to a failed verification reads the provider again, and that read can be interrupted itself.
func TestFuncQueryPlan_InterruptedAfterFailedVerification(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantMsg    string
	}{
		"the request is canceled":          {context.Canceled, 499, "query canceled"},
		"the request times out":            {context.DeadlineExceeded, 504, "query timed out"},
		"PostgreSQL cancels the query":     {&pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}, 504, "statement timeout"},
		"the read fails for other reasons": {&pgconn.PgError{Code: "42501", Message: "permission denied"}, 503, "changed during the request"},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			pt.expectRankedRead(500).WillReturnRows(emptyStatementRows(false)).RowsWillBeClosed()
			pt.mock.ExpectQuery(preferredStatsProviderPattern + planProviderMembershipPattern).WillReturnError(tc.err)
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			assert.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
		})
	}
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
					pt.expectProvider(pgssSource, planProviderExtensionOID, 0, false, "1.11")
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

	reader := statsViewReader{view: statsViewIdentity{statsView: pgssSource}, timeout: (Config{}).queryPlanTimeout()}
	err := &pgconn.PgError{Code: "22021", Message: "invalid byte sequence"}
	for _, tc := range []struct {
		ctx    context.Context
		status int
	}{
		{canceled, 499},
		{expired, 504},
	} {
		resp := reader.readError(tc.ctx, err, "listing statements")
		assert.Equal(t, tc.status, resp.Status, resp.Message)
	}
}

func TestFuncQueryPlan_PgStatMonitorProvenance(t *testing.T) {
	const id = `[5, 10, "7", true, "client", "127.0.0.1"]`
	const classifiedRows = `FROM "public"\."pg_stat_monitor" s WHERE s\.cmd_type OPERATOR\(pg_catalog\.<>\) 0 GROUP BY`
	pt := newPlanTest(t, Config{})
	pt.expectPgsmProvider()
	pt.expectStatementRead(classifiedRows + `.*ORDER BY q\."totalTime"`).WillReturnRows(emptyStatementRows(true))
	pt.expectStatementRead(classifiedRows+`.*`+planStatementIDsFilter, []string{id}).WillReturnRows(emptyStatementRows(true))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + statementOptionID(id)}})
	require.Equal(t, 404, resp.Status, resp.Message)
	assert.Empty(t, pt.databases)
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
		truncated = append(truncated, strings.Contains(opt.Name, selectorReason(reasonTruncated)))
	}
	assert.Equal(t, []bool{true, true, false, false}, truncated)
}

// The prefix pg_stat_monitor keeps can show that Netdata never explains a statement: that reason wins, and the
// statement leaves the selector.
func TestFuncQueryPlan_PgStatMonitorTruncatedUtility(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`SELECT setting FROM pg_catalog\.pg_settings WHERE name = 'pg_stat_monitor\.pgsm_query_max_len'`).
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("40"))
	utility := shopStatement("[1]", "CREATE ROLE r PASSWORD 'secret-and-more'")
	read := shopStatement("[2]", "SELECT "+strings.Repeat("x", 33))
	pt.expectRankedRead(500).WillReturnRows(statementRows(utility, read))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, []funcapi.ParamOption{{
		ID:       statementOptionID("[2]"),
		Name:     "SELECT " + strings.Repeat("x", 33) + " · shop · app (" + selectorReason(reasonTruncated) + ")",
		Disabled: true,
	}}, selectorOptions(t, resp))
}
