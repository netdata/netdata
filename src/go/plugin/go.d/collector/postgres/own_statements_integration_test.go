// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownStatementsTestApp is what an application sharing the monitoring role runs: no constant for pg_stat_statements
// to replace, and a plan to show.
const ownStatementsTestApp = "SELECT current_user AS application"

// ownStatementsTest is a monitoring login with pg_monitor that has run ownStatementsTestApp on a connection of its own,
// as an application sharing the role does.
type ownStatementsTest struct {
	cluster  testCluster
	login    string
	loginDSN string
}

func newOwnStatementsTest(t *testing.T) ownStatementsTest {
	t.Helper()
	cluster := openQueryPlanTestCluster(t, testDSNEnv)
	ctx := context.Background()
	var installed bool
	require.NoError(t, cluster.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT FROM pg_extension WHERE extname = 'pg_stat_statements')`).Scan(&installed))
	if !installed {
		t.Skip("needs pg_stat_statements in the DSN database")
	}
	login, password := "netdata_own_"+strings.ToLower(rand.Text()), rand.Text()
	loginIdent := cluster.createLogin(t, login, password)
	_, err := cluster.admin.ExecContext(ctx, "GRANT pg_monitor TO "+loginIdent)
	require.NoError(t, err)
	loginDSN := testRoleDSN(t, cluster.dsn, "", login, password)
	_, err = openTestDB(t, loginDSN, "").ExecContext(ctx, ownStatementsTestApp)
	require.NoError(t, err)
	return ownStatementsTest{cluster: cluster, login: login, loginDSN: loginDSN}
}

// recordedTexts returns the texts pg_stat_statements recorded for the login, split by the marker.
func (o ownStatementsTest) recordedTexts(t *testing.T) (own, other []string) {
	t.Helper()
	rows, err := o.cluster.admin.QueryContext(context.Background(), `
SELECT query, `+pgfunc.OwnStatementSQL("query")+`
FROM pg_stat_statements
WHERE userid = (SELECT oid FROM pg_roles WHERE rolname = $1)
ORDER BY query`, o.login)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var text string
		var marked sql.NullBool
		require.NoError(t, rows.Scan(&text, &marked))
		if marked.Bool {
			own = append(own, text)
		} else {
			other = append(other, text)
		}
	}
	require.NoError(t, rows.Err())
	return own, other
}

// Every statement the collector and its Functions send, over the pools and the plan connections, starts with the
// marker; the application's statement under the same role does not.
func TestOwnStatementMarkerPostgreSQL(t *testing.T) {
	o := newOwnStatementsTest(t)
	c := newTestCollector(t, o.loginDSN)
	require.NoError(t, c.Check(context.Background()))
	require.NoError(t, collectCycle(t, c))
	for _, method := range pgfunc.Methods() {
		if method.ID != "query-plan" {
			callFunction(t, c, method.ID)
		}
	}
	resp := automaticQueryPlan(t, c)
	require.Equal(t, 200, resp.Status, "the displayed statement is explained on a plan connection: %s", resp.Message)

	own, other := o.recordedTexts(t)
	assert.Equal(t, []string{ownStatementsTestApp}, other, "statements recorded for the login without the marker")
	assert.NotEmpty(t, own, "the collector's statements")
}

// automaticQueryPlan requests Query Plan without a statement, so it shows its automatic choice.
func automaticQueryPlan(t *testing.T, c *Collector) *funcapi.FunctionResponse {
	t.Helper()
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, "query-plan")
	defer cancel()
	return router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan"})
}
