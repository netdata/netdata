// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

func TestTargetDatabaseConfig(t *testing.T) {
	dir := t.TempDir()
	passfile := filepath.Join(dir, "pgpass")
	servicefile := filepath.Join(dir, "pg_service.conf")
	database := "caf\xe9" + ` +'\&=?` // Database startup names and passfile entries are byte-exact.
	passfileDatabase := strings.ReplaceAll(database, `\`, `\\`)
	require.NoError(t, os.WriteFile(passfile, []byte(
		"127.0.0.1:5432:metrics:netdata:metrics-password\n"+
			"127.0.0.1:5432:"+passfileDatabase+":netdata:shop-password\n"), 0600))
	require.NoError(t, os.WriteFile(servicefile, []byte(
		"[netdata]\nhost=127.0.0.1\nport=5432\nuser=netdata\ndbname=metrics\npassfile="+passfile+"\n"), 0600))
	t.Setenv("PGDATABASE", "metrics")
	t.Setenv("PGPASSWORD", "")
	t.Setenv("PGPASSFILE", passfile)
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGSERVICEFILE", servicefile)
	t.Setenv("PGSSLMODE", "disable")

	for _, tt := range []struct {
		name        string
		dsn         string
		password    string
		application string
	}{
		{"URI database path", "postgres://netdata@127.0.0.1:5432/metrics", "shop-password", ""},
		{"URI database query", "postgresql://netdata@127.0.0.1:5432/metrics?database=other&dbname=metrics&application_name=query+plan&", "shop-password", "query+plan"},
		{"URI explicit password", "postgres://netdata:job?password@127.0.0.1:5432/metrics", "job?password", ""},
		{"URI IPv6 zone", "postgres://netdata:job@127.0.0.1,[fe80::1%25net?zone]/metrics", "job", ""},
		{"keyword database", "host=127.0.0.1 port=5432 user=netdata dbname=metrics", "shop-password", ""},
		{"keyword empty value", "host=127.0.0.1 port=5432 user=netdata dbname=metrics application_name=  ", "shop-password", ""},
		{"keyword trailing escape", `host=127.0.0.1 port=5432 user=netdata dbname=metrics application_name=collector\`, "shop-password", "collector"},
		{"keyword escaped space", `host=127.0.0.1 port=5432 user=netdata dbname=metrics application_name=collector\ `, "shop-password", "collector "},
		{"keyword explicit password", "host=127.0.0.1 port=5432 user=netdata dbname=metrics password='job password'", "job password", ""},
		{"environment database", "host=127.0.0.1 port=5432 user=netdata", "shop-password", ""},
		{"service database and passfile", "service=netdata", "shop-password", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.dsn == "service=netdata" {
				t.Setenv("PGPASSFILE", filepath.Join(dir, "absent"))
			}
			cfg, err := targetDatabaseConfig(tt.dsn, database)
			require.NoError(t, err)
			require.Equal(t, database, cfg.Database)
			require.Equal(t, tt.password, cfg.Password)
			require.Equal(t, tt.application, cfg.RuntimeParams["application_name"])
		})
	}
}

func TestDatabaseConnConfigError(t *testing.T) {
	collector := &Collector{Config: Config{DSN: "password = 'example' port=bad"}}
	_, err := collector.openSecondaryConnection("shop")
	require.EqualError(t, err, errTargetConfig.Error())
	_, err = (functionDeps{collector: collector}).ConnectDatabase(t.Context(), "shop")
	require.EqualError(t, err, errTargetConfig.Error())
}

// Use PGHOST, PGPORT and PGUSER for a password-authenticated login with CONNECT on metrics and shop.
func TestSecondaryDatabasePassfilePostgreSQL(t *testing.T) {
	password := os.Getenv("NETDATA_POSTGRES_PASSFILE_TEST_PASSWORD")
	if password == "" {
		t.Skip("set NETDATA_POSTGRES_PASSFILE_TEST_PASSWORD for the isolated password-authenticated fixture; dbtest/run.sh sets it up")
	}
	for _, key := range []string{"PGHOST", "PGPORT", "PGUSER"} {
		if os.Getenv(key) == "" {
			t.Skipf("set %s for the isolated password-authenticated fixture; dbtest/run.sh sets it up", key)
		}
	}
	passfile := filepath.Join(t.TempDir(), "pgpass")
	t.Setenv("PGPASSFILE", passfile)
	t.Setenv("PGPASSWORD", "")
	t.Setenv("PGSERVICE", "")
	writeEntry := func(t *testing.T, database string) {
		t.Helper()
		escaped := strings.NewReplacer(`\`, `\\`, ":", `\:`).Replace(password)
		require.NoError(t, os.WriteFile(passfile, []byte("*:*:"+database+":*:"+escaped+"\n"), 0600))
	}
	writeEntry(t, "metrics")
	c := New()
	c.DSN = "dbname=metrics"
	ctx := t.Context()
	t.Run("secondary metrics with only the job entry", func(t *testing.T) {
		db, err := c.openSecondaryConnection("shop")
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		var database string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT current_database()").Scan(&database))
		require.Equal(t, "shop", database)
	})
	deps := functionDeps{collector: c}
	t.Run("Query Plan with only the job entry", func(t *testing.T) {
		conn, err := deps.ConnectDatabase(ctx, "shop")
		if conn != nil {
			defer func() { _ = conn.Close(ctx) }()
		}
		var pgErr *pgconn.PgError
		require.ErrorAs(t, err, &pgErr)
		require.Equal(t, "28P01", pgErr.Code)
	})
	for _, entry := range []string{"shop", "*"} {
		t.Run("Query Plan with entry "+entry, func(t *testing.T) {
			writeEntry(t, entry)
			conn, err := deps.ConnectDatabase(ctx, "shop")
			require.NoError(t, err)
			defer func() { _ = conn.Close(ctx) }()
			row, err := conn.QueryRow(ctx, "SELECT current_database()")
			require.NoError(t, err)
			require.Equal(t, []string{"shop"}, row)
		})
	}
}
