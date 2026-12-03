// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDatabaseConnConfig(t *testing.T) {
	dir := t.TempDir()
	passfile := filepath.Join(dir, "pgpass")
	servicefile := filepath.Join(dir, "pg_service.conf")
	database := `shop +'\&=?`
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
			collector := &Collector{Config: Config{DSN: tt.dsn}}
			cfg, err := collector.databaseConnConfig(database)
			require.NoError(t, err)
			require.Equal(t, database, cfg.Database)
			require.Equal(t, tt.password, cfg.Password)
			require.Equal(t, tt.application, cfg.RuntimeParams["application_name"])
		})
	}
}

func TestDatabaseConnConfigError(t *testing.T) {
	collector := &Collector{Config: Config{DSN: "password = 'example' port=bad"}}
	_, err := collector.databaseConnConfig("shop")
	require.EqualError(t, err, errTargetConfig.Error())
}
