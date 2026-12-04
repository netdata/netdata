// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPlanStatementSelectionPostgreSQL(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, queryPlanTestDSNEnv)
	ctx := context.Background()
	admin := cluster.admin
	database, version := cluster.database, cluster.version

	role := "qp_review_" + strings.ToLower(rand.Text())
	password := rand.Text()
	schema := cluster.createLogin(t, role, password)
	_, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema+" AUTHORIZATION "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
	})

	dsn := queryPlanTestRoleDSN(t, cluster.dsn, "", role, password)
	db := openTestDB(t, dsn, "")
	table := schema + ".readings"
	view := schema + ".locked_readings"
	domain := schema + ".required_reading"
	partitioned := schema + ".partitioned_readings"
	for _, stmt := range []string{
		"CREATE TABLE " + table + " (update integer)",
		"INSERT INTO " + table + " VALUES (4)",
		"CREATE VIEW " + view + " AS SELECT update FROM " + table + " FOR SHARE",
		"CREATE DOMAIN " + domain + " AS integer NOT NULL",
		"CREATE TABLE " + partitioned + " (value integer) PARTITION BY RANGE (value)",
		"CREATE TABLE " + schema + ".lower_readings PARTITION OF " + partitioned + " FOR VALUES FROM (0) TO (10)",
		"CREATE TABLE " + schema + ".upper_readings PARTITION OF " + partitioned + " FOR VALUES FROM (10) TO (20)",
		"INSERT INTO " + partitioned + " VALUES (4), (14)",
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	longPrefix := "SELECT update\n  /* source layout "
	longRead := longPrefix + strings.Repeat("é", 5_000) + " */\nFROM " + table + " LIMIT 1"
	for _, stmt := range []string{longRead, "SELECT update FROM " + view, "SELECT 4::" + domain} {
		var value int
		require.NoError(t, db.QueryRowContext(ctx, stmt).Scan(&value))
		require.Equal(t, 4, value)
	}
	partitionRead := "SELECT value FROM " + partitioned + " WHERE value = $1"
	var value int
	require.NoError(t, db.QueryRowContext(ctx, partitionRead, 4).Scan(&value))
	require.Equal(t, 4, value)

	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	info := router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
	require.Equal(t, 200, info.Status, info.Message)
	require.Len(t, info.RequiredParams, 1)
	require.Equal(t, "statement", info.RequiredParams[0].ID)
	findOption := func(t *testing.T, name string) funcapi.ParamOption {
		t.Helper()
		for _, option := range info.RequiredParams[0].Options {
			if strings.Contains(option.Name, name) {
				require.False(t, option.Disabled, option.Name)
				require.NotEmpty(t, option.ID)
				return option
			}
		}
		t.Fatalf("no statement option matching %q", name)
		return funcapi.ParamOption{}
	}
	explain := func(id string) *funcapi.FunctionResponse {
		return router.HandleRaw(ctx, funcapi.RawMethodRequest{
			Method: "query-plan", Args: []string{"statement:" + id},
		})
	}

	t.Run("long read by selector ID", func(t *testing.T) {
		prefix := database + " · " + role + " · SELECT · "
		option := findOption(t, prefix)
		rowID, err := base64.RawURLEncoding.DecodeString(option.ID)
		require.NoError(t, err)
		assert.Equal(t, prefix+string(rowID)+" (full text checked before explaining)", option.Name)
		resp := explain(option.ID)
		rows := functionRows(t, resp)
		require.Len(t, rows, 2)
		assert.Equal(t, "Limit", rows[0]["nodeType"])
		assert.Equal(t, role+".readings", rows[1]["relation"], "the table and LIMIT are beyond the selector preview")
		assert.Contains(t, resp.Help, "Statement: "+longPrefix)
	})
	t.Run("view with rewritten row locking", func(t *testing.T) {
		resp := explain(findOption(t, "SELECT update FROM "+view).ID)
		assert.Equal(t, 400, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, "locks rows")
		assert.Nil(t, resp.Data)
	})
	t.Run("domain parameter", func(t *testing.T) {
		resp := explain(findOption(t, "SELECT $1::"+domain).ID)
		if version < 160000 {
			assert.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "NULL parameter values")
			assert.Nil(t, resp.Data)
			return
		}
		assert.NotEmpty(t, functionRows(t, resp))
	})
	t.Run("partition bound parameter", func(t *testing.T) {
		resp := explain(findOption(t, partitionRead).ID)
		if version < 160000 {
			assert.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "omitted partition scans")
			assert.Nil(t, resp.Data)
			return
		}
		var scanned []string
		for _, row := range functionRows(t, resp) {
			if relation, ok := row["relation"].(string); ok && relation != "" {
				scanned = append(scanned, relation)
			}
		}
		assert.ElementsMatch(t, []string{role + ".lower_readings", role + ".upper_readings"}, scanned)
	})
}
