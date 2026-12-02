// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NETDATA_POSTGRES_TEST_DSN names a role on a cluster with pg_stat_statements loaded and created in the DSN database.

func TestFunctionsDoNotWaitForMetricsPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t)

	// Hold the only metrics connection, as a slow metric query would.
	held, err := c.db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	for _, method := range functionMethods {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		params, err := c.funcRouter.MethodParams(ctx, method)
		require.NoError(t, err, method)
		response := c.funcRouter.Handle(ctx, method, funcapi.ResolveParams(params, nil))
		cancel()
		assert.Equal(t, 200, response.Status, "%s: %s", method, response.Message)
	}
}

func TestMetricsDoNotWaitForFunctionsPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t)

	// Hold the only Function connection, as a slow Function query would.
	held, err := c.functionDB.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	assert.NotNil(t, c.Collect(context.Background()))
}

func TestFunctionsShareTheOnlyConnectionPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	secret := make([]byte, 16)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	password := hex.EncodeToString(secret)

	admin := openTestDB(t, dsn, "")
	for _, stmt := range []string{
		`DROP ROLE IF EXISTS pgplans_one_conn`,
		fmt.Sprintf(`CREATE ROLE pgplans_one_conn LOGIN CONNECTION LIMIT 1 PASSWORD '%s'`, password),
		`GRANT pg_monitor TO pgplans_one_conn`,
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, "role setup")
	}
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.User, cfg.Password = "pgplans_one_conn", password
	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })

	c := New()
	c.DSN = connStr
	c.DBSelector = "" // no connections to other databases
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NotNil(t, c.Collect(ctx))

	for range 2 {
		for _, method := range functionMethods {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			params, err := c.funcRouter.MethodParams(ctx, method)
			require.NoError(t, err, method)
			params = funcapi.MergeParamConfigs(methodRequiredParams(method), params)
			response := c.funcRouter.Handle(ctx, method, funcapi.ResolveParams(params, nil))
			cancel()
			assert.Equal(t, 200, response.Status, "%s: %s", method, response.Message)
		}
		assert.NotNil(t, c.Collect(ctx), "metrics keep working")
	}
	assert.True(t, c.functionsShareMetricsDB.Load())
}

func methodRequiredParams(method string) []funcapi.ParamConfig {
	for _, m := range pgfunc.Methods() {
		if m.ID == method {
			return m.RequiredParams
		}
	}
	return nil
}

func newPoolTestCollector(t *testing.T) *Collector {
	t.Helper()
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name a test cluster")
	}
	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NotNil(t, c.Collect(context.Background()))
	return c
}
