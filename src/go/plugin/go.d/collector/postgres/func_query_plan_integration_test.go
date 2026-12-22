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
	cluster := openQueryPlanTestCluster(t, testDSNEnv)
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

	dsn := testRoleDSN(t, cluster.dsn, "", role, password)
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

	c := newTestCollector(t, dsn)
	require.NoError(t, c.Check(ctx))
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	info := router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
	require.Equal(t, 200, info.Status, info.Message)
	findOption := func(t *testing.T, name string) funcapi.ParamOption {
		t.Helper()
		for _, option := range queryPlanStatementOptions(t, info) {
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
			Method: "query-plan", Args: []string{"statement:" + id, "plan:generic"},
		})
	}

	t.Run("long read by selector ID", func(t *testing.T) {
		// The label starts with the start of the text on one line, shortened.
		option := findOption(t, "SELECT update /* source layout ééé")
		assert.True(t, strings.HasPrefix(option.Name, "SELECT update /* source layout ééé"), option.Name)
		assert.Contains(t, option.Name, "... · ")
		assert.True(t, strings.HasSuffix(option.Name, " · "+database+" · "+role), option.Name)
		rowID, err := base64.RawURLEncoding.DecodeString(option.ID)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(rowID), "["), "the option ID encodes a Top Queries Row ID")
		resp := explain(option.ID)
		rows := functionRows(t, resp)
		require.Len(t, rows, 2)
		assert.Equal(t, "Limit", rows[0]["Node Type"])
		assert.Equal(t, role+".readings", rows[1]["Relation"], "the table and LIMIT are beyond the selector preview")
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
			if relation, ok := row["Relation"].(string); ok && relation != "" {
				scanned = append(scanned, relation)
			}
		}
		assert.ElementsMatch(t, []string{role + ".lower_readings", role + ".upper_readings"}, scanned)
	})
}

// Statements outlive changes to their database's connection policy. The statistics view in the listing
// database keeps serving them even when the planning login can no longer connect to their database.
func TestQueryPlanDatabaseAccessPostgreSQL(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, testDSNEnv)
	ctx := t.Context()
	name := "qp_access_" + strings.ToLower(rand.Text())
	password := rand.Text()
	cluster.createLogin(t, name, password)
	target := cluster.createDatabase(t, name)
	dsn := testRoleDSN(t, cluster.dsn, "", name, password)
	work := openTestDB(t, dsn, name)
	_, err := work.ExecContext(ctx, "SELECT count(*) FROM pg_catalog.pg_class WHERE relpages > 10")
	require.NoError(t, err)
	require.NoError(t, work.Close())

	c := newTestCollector(t, dsn)
	require.NoError(t, c.Check(ctx))
	router := c.funcRouter.(funcapi.RawMethodHandler)
	info := func() funcapi.ParamOption {
		t.Helper()
		resp := router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
		require.Equal(t, 200, resp.Status, resp.Message)
		for _, opt := range queryPlanStatementOptions(t, resp) {
			if strings.Contains(opt.Name, " · "+name+" · "+name) && strings.Contains(opt.Name, "pg_class") {
				return opt
			}
		}
		t.Fatal("missing statement from the target database")
		return funcapi.ParamOption{}
	}
	opt := info()
	require.False(t, opt.Disabled)
	request := funcapi.RawMethodRequest{Method: "query-plan", Args: []string{"statement:" + opt.ID, "plan:generic"}}
	require.Equal(t, 200, router.HandleRaw(ctx, request).Status)

	exec := func(query string) {
		t.Helper()
		_, err := cluster.admin.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	checkBlocked := func() {
		t.Helper()
		blocked := info()
		assert.Equal(t, opt.ID, blocked.ID)
		assert.True(t, blocked.Disabled)
		assert.Contains(t, blocked.Name, "cannot connect")
		resp := router.HandleRaw(ctx, request)
		assert.Equal(t, 400, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, "cannot connect")
	}
	exec("REVOKE CONNECT ON DATABASE " + target + " FROM PUBLIC")
	checkBlocked()
	exec("GRANT CONNECT ON DATABASE " + target + " TO PUBLIC")
	exec("ALTER DATABASE " + target + " ALLOW_CONNECTIONS false")
	checkBlocked()
	exec("ALTER DATABASE " + target + " ALLOW_CONNECTIONS true")
	assert.Equal(t, 200, router.HandleRaw(ctx, request).Status)
}
