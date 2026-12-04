// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPlanTargetRolesPostgreSQL(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, queryPlanTestDSNEnv)
	ctx := context.Background()
	dsn, admin, version := cluster.dsn, cluster.admin, cluster.version

	exec := func(t *testing.T, stmt string) {
		t.Helper()
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	suffix := strings.ToLower(rand.Text())
	login := "qp_login_" + suffix
	app := "qp_app_" + suffix
	reduced := "qp_reduced_" + suffix
	password := rand.Text()
	loginIdent := cluster.createLogin(t, login, password)
	appIdent := cluster.createLogin(t, app, password)
	reducedIdent := cluster.createLogin(t, reduced, password)
	schema := "qp_roles_" + suffix
	schemaIdent := pgx.Identifier{schema}.Sanitize()
	relation := schema + ".readings"
	exec(t, "CREATE SCHEMA "+schemaIdent)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schemaIdent+" CASCADE")
		assert.NoError(t, err)
	})
	for _, stmt := range []string{
		"GRANT pg_read_all_stats TO " + loginIdent,
		"GRANT " + reducedIdent + " TO " + loginIdent,
		"CREATE TABLE " + relation + " (value integer)",
		"INSERT INTO " + relation + " VALUES (7)",
		"GRANT USAGE ON SCHEMA " + schemaIdent + " TO " + strings.Join([]string{loginIdent, appIdent, reducedIdent}, ", "),
		"GRANT SELECT ON " + relation + " TO " + strings.Join([]string{loginIdent, appIdent, reducedIdent}, ", "),
		"ALTER ROLE " + appIdent + " SET search_path = public",
	} {
		exec(t, stmt)
	}
	appDB := openTestDB(t, queryPlanTestRoleDSN(t, dsn, "", app, password), "")
	statement := "SELECT value FROM " + relation
	var value int
	require.NoError(t, appDB.QueryRowContext(ctx, statement).Scan(&value))
	require.Equal(t, 7, value)

	loginDSN := queryPlanTestRoleDSN(t, dsn, "", login, password)
	c := New()
	c.DSN = loginDSN
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
	var id string
	for _, row := range functionRows(t, callTopQueries(t, c, "calls")) {
		if row["user"] == app && row["query"] == statement {
			id, _ = row["rowId"].(string)
			break
		}
	}
	require.NotEmpty(t, id, "the test statement has a real Top Queries Row ID")
	id = base64.RawURLEncoding.EncodeToString([]byte(id))

	grant := "GRANT " + loginIdent + " TO " + appIdent
	revoke := "REVOKE " + loginIdent + " FROM " + appIdent
	assumptionOnly := grant
	if version < 160000 {
		exec(t, "ALTER ROLE "+appIdent+" NOINHERIT")
	} else {
		assumptionOnly += " WITH INHERIT FALSE, SET TRUE"
	}

	type roleScenario struct {
		name          string
		beforeListing string
		beforeConnect string
		targetSetup   string
		privileged    bool
		preview       bool
		planAll       bool
		status        int
	}
	scenarios := []roleScenario{
		{
			name:          "assumption without inheritance",
			beforeListing: assumptionOnly,
			preview:       true,
			status:        200,
		},
		{
			name:          "grant after listing",
			beforeConnect: assumptionOnly,
			status:        200,
		},
		{
			name:          "revoke after listing",
			beforeListing: assumptionOnly,
			beforeConnect: revoke,
			preview:       true,
			status:        400,
		},
		{
			name:          "switched monitoring role",
			beforeListing: assumptionOnly,
			targetSetup:   "SET ROLE " + reducedIdent,
			preview:       true,
			status:        400,
		},
		{
			name:    "safe widening",
			preview: true,
			planAll: true,
			status:  200,
		},
		{
			name:        "privileged login under reduced session authorization",
			targetSetup: "SET SESSION AUTHORIZATION " + reducedIdent,
			privileged:  true,
			preview:     false,
			planAll:     true,
			status:      503,
		},
	}
	if version >= 160000 {
		scenarios = append(scenarios, roleScenario{
			name:          "inheritance without assumption",
			beforeListing: grant + " WITH INHERIT TRUE, SET FALSE",
			status:        400,
		})
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			if tc.beforeListing != "" {
				exec(t, tc.beforeListing)
			}
			if tc.beforeListing != "" || tc.beforeConnect != "" {
				t.Cleanup(func() { exec(t, revoke) })
			}
			collector := c
			if tc.privileged {
				collector = New()
				collector.DSN = dsn
				require.NoError(t, collector.Init(ctx))
				t.Cleanup(func() { collector.Cleanup(ctx) })
				require.NoError(t, collector.Check(ctx))
			}
			deps := functionDeps{collector: collector}
			dials, statementCalls := 0, 0
			router := pgfunc.NewRouter(queryPlanRoleTestDeps{
				functionDeps: deps,
				connect: func(ctx context.Context, database string) (pgfunc.PlanConn, error) {
					dials++
					if tc.beforeConnect != "" {
						if _, err := admin.ExecContext(ctx, tc.beforeConnect); err != nil {
							return nil, err
						}
					}
					conn, err := deps.ConnectDatabase(ctx, database)
					if err != nil {
						return nil, err
					}
					if tc.targetSetup != "" {
						_, err := conn.SimpleQuery(ctx, tc.targetSetup)
						if err != nil {
							_ = conn.Close(ctx)
							return nil, err
						}
					}
					if tc.status != 200 {
						conn = queryPlanNoStatementConn{
							PlanConn: conn,
							relation: relation,
							calls:    &statementCalls,
						}
					}
					return conn, nil
				},
			}, pgfunc.Config{
				Functions: pgfunc.FunctionsConfig{
					QueryPlan: pgfunc.QueryPlanConfig{PlanAllStatements: tc.planAll},
				},
				Timeout: collector.Timeout.Duration(),
			})
			raw, ok := router.(funcapi.RawMethodHandler)
			require.True(t, ok)
			info := raw.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
			require.Equal(t, 200, info.Status, info.Message)
			require.Len(t, info.RequiredParams, 1)
			var selected *funcapi.ParamOption
			for i := range info.RequiredParams[0].Options {
				option := &info.RequiredParams[0].Options[i]
				if option.ID == id {
					selected = option
					break
				}
			}
			require.NotNil(t, selected, "the recorded statement is in the selector")
			require.Equal(t, !tc.preview, selected.Disabled, selected.Name)
			require.Zero(t, dials, "preview never connects to the target")
			resp := raw.HandleRaw(
				ctx,
				funcapi.RawMethodRequest{Method: "query-plan", Args: []string{"statement:" + id}},
			)
			assert.Equal(t, 1, dials, "the explicit selection is checked on the target")
			assert.Zero(t, statementCalls, "the target refusal precedes all statement-derived protocol calls")
			require.Equal(t, tc.status, resp.Status, resp.Message)
			switch tc.status {
			case 200:
				rows := functionRows(t, resp)
				require.NotEmpty(t, rows)
				assert.Equal(t, relation, rows[0]["relation"])
			case 400:
				if tc.targetSetup != "" {
					assert.Contains(
						t,
						resp.Message,
						"default planning requires the monitoring login, session role and effective role to match",
					)
				} else {
					assert.Contains(t, resp.Message, "cannot assume the monitoring role")
				}
				assert.Nil(t, resp.Data)
			case 503:
				assert.Contains(t, resp.Message, "plan_all_statements")
				assert.Contains(t, resp.Message, "non-superuser")
				assert.Nil(t, resp.Data)
			}
		})
	}
}

type queryPlanRoleTestDeps struct {
	functionDeps
	connect func(context.Context, string) (pgfunc.PlanConn, error)
}

func (d queryPlanRoleTestDeps) ConnectDatabase(ctx context.Context, database string) (pgfunc.PlanConn, error) {
	return d.connect(ctx, database)
}

// Refusal cases keep the real target connection for the role decision and stop any unexpected statement text
// before it reaches PostgreSQL.
type queryPlanNoStatementConn struct {
	pgfunc.PlanConn
	relation string
	calls    *int
}

func (c queryPlanNoStatementConn) SimpleQuery(ctx context.Context, sql string) ([]string, error) {
	if err := c.check(sql); err != nil {
		return nil, err
	}
	return c.PlanConn.SimpleQuery(ctx, sql)
}

func (c queryPlanNoStatementConn) Query(ctx context.Context, sql string, args ...string) ([]string, error) {
	if err := c.check(sql, args...); err != nil {
		return nil, err
	}
	return c.PlanConn.Query(ctx, sql, args...)
}

func (c queryPlanNoStatementConn) QueryRow(ctx context.Context, sql string, args ...string) ([]string, error) {
	if err := c.check(sql, args...); err != nil {
		return nil, err
	}
	return c.PlanConn.QueryRow(ctx, sql, args...)
}

func (c queryPlanNoStatementConn) Parse(context.Context, string) error {
	return c.unexpectedStatement()
}

func (c queryPlanNoStatementConn) check(sql string, args ...string) error {
	if strings.Contains(sql, c.relation) || strings.HasPrefix(sql, "PREPARE ") || strings.HasPrefix(sql, "EXPLAIN ") {
		return c.unexpectedStatement()
	}
	for _, arg := range args {
		if strings.Contains(arg, c.relation) {
			return c.unexpectedStatement()
		}
	}
	return nil
}

func (c queryPlanNoStatementConn) unexpectedStatement() error {
	(*c.calls)++
	return errors.New("statement reached a target connection that should refuse it")
}
