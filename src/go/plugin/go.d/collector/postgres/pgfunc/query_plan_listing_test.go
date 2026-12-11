// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"testing"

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
			assert.Empty(t, pt.databases, "refusing the statistics view prevents a target dial")
			assert.Zero(t, pt.db.Stats().InUse, "refusing the statistics view returns the pool connection")
		})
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
				"info": {Info: true}, "automatic": {}, "by ID": {Args: []string{"statement:" + statementOptionID("[1]")}},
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
