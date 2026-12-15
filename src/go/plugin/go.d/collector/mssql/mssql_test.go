// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	require.NotNil(t, dataConfigJSON)
	require.NotNil(t, dataConfigYAML)
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.DSN = "sqlserver://localhost:1433"

	assert.NoError(t, c.Init(context.Background()))
	defer c.Cleanup(context.Background())
}

func TestCollector_Init_EmptyDSN(t *testing.T) {
	c := New()
	c.DSN = ""

	assert.Error(t, c.Init(context.Background()))
}

func TestCollector_Init_InvalidAzureADConfig(t *testing.T) {
	c := New()
	c.CloudAuth.Provider = cloudauth.ProviderAzureAD
	c.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{
		Mode: cloudauth.AzureADAuthModeServicePrincipal,
		ModeServicePrincipal: &cloudauth.AzureADModeServicePrincipalConfig{
			ClientID: "client-id",
			TenantID: "tenant-id",
		},
	}
	// Missing client_secret.

	assert.Error(t, c.Init(context.Background()))
}

func TestCollector_openConnection_AzureADRequiresURLDSN(t *testing.T) {
	c := New()
	c.DSN = "server=localhost;database=master"
	c.CloudAuth.Provider = cloudauth.ProviderAzureAD
	c.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{Mode: cloudauth.AzureADAuthModeDefault}

	db, err := c.openConnection(t.Context())
	assert.Nil(t, db)
	assert.ErrorContains(t, err, "error preparing cloud auth SQL Server DSN")
}

func TestCollector_resolveConnectionParams_AzureADRewritesDSNAndDriver(t *testing.T) {
	c := New()
	c.DSN = "sqlserver://localhost:1433?database=master"
	c.CloudAuth.Provider = cloudauth.ProviderAzureAD
	c.CloudAuth.AzureAD = &cloudauth.AzureADAuthConfig{Mode: cloudauth.AzureADAuthModeDefault}

	driverName, dsn, err := c.resolveConnectionParams()
	require.NoError(t, err)

	assert.Equal(t, sqladapter.MSSQLAzureDriverName, driverName)
	assert.Contains(t, dsn, "fedauth=ActiveDirectoryDefault")
}

func TestCollector_Configuration(t *testing.T) {
	c := New()

	// Verify defaults
	assert.Equal(t, "sqlserver://localhost:1433", c.DSN)
	assert.False(t, c.CollectDisabledJobs)
}

func TestParseMajorVersion(t *testing.T) {
	tests := []struct {
		version  string
		expected int
	}{
		{"16.0.4175.1", 16},
		{"15.0.4198.2", 15},
		{"14.0.3456.2", 14},
		{"13.0.6300.2", 13},
		{"12.0.6024.0", 12},
		{"11.0.7001.0", 11},
		{"", 0},
		{"invalid", 0},
		{"abc.def", 0},
	}

	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			assert.Equal(t, tt.expected, parseMajorVersion(tt.version))
		})
	}
}

func TestQueryVersionIncludesEngineEdition(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("ProductVersion.*EngineEdition").
		WillReturnRows(sqlmock.NewRows([]string{"version", "engine_edition"}).AddRow("16.0.4265.3", 3))

	c := New()
	c.db = db

	version, engineEdition, err := c.queryVersion(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "16.0.4265.3", version)
	assert.Equal(t, 3, engineEdition)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestEnsureEngineEditionAlsoCachesVersion(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("ProductVersion.*EngineEdition").
		WillReturnRows(sqlmock.NewRows([]string{"version", "engine_edition"}).AddRow("16.0.4265.3", 3))

	c := New()
	c.functionDB = db

	edition, err := c.ensureEngineEdition(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, edition)
	assert.Equal(t, 16, c.currentMajorVersion())
	assert.Equal(t, "16.0.4265.3", c.version)

	// Both properties are cached, so the second call does no database I/O.
	edition, err = c.ensureEngineEdition(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, edition)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestEnsureEngineEditionCachesUnparsableVersion(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer db.Close()

	mock.ExpectQuery("ProductVersion.*EngineEdition").
		WillReturnRows(sqlmock.NewRows([]string{"version", "engine_edition"}).AddRow("invalid", 3))

	c := New()
	c.functionDB = db

	edition, err := c.ensureEngineEdition(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, edition)
	assert.Equal(t, 0, c.currentMajorVersion())

	// A successful query is cached even when the version cannot be parsed.
	edition, err = c.ensureEngineEdition(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 3, edition)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestAGDatabaseReplicaQuery(t *testing.T) {
	assert.Equal(t, queryAGDatabaseReplicasPre16, agDatabaseReplicaQuery(11))
	assert.Equal(t, queryAGDatabaseReplicasPre16, agDatabaseReplicaQuery(12))
	assert.Equal(t, queryAGDatabaseReplicas16, agDatabaseReplicaQuery(13))
	assert.Equal(t, queryAGDatabaseReplicas16, agDatabaseReplicaQuery(14))
	assert.Equal(t, queryAGDatabaseReplicas16, agDatabaseReplicaQuery(15))
	assert.Equal(t, queryAGDatabaseReplicas16, agDatabaseReplicaQuery(16))
}

func TestQueryJobLastExecutionsAvoidsSQLServer2012OnlyFunctions(t *testing.T) {
	for _, query := range []string{queryJobLastExecutions, queryJobLastExecutionsAll} {
		query = strings.ToUpper(query)
		assert.NotContains(t, query, "TRY_CONVERT")
		assert.NotContains(t, query, "LEAD(")
	}
}

func TestSQLAgentExecutionQuerySelection(t *testing.T) {
	assert.Contains(t, queryJobLastExecutions, "AND j.enabled = 1")
	assert.NotContains(t, queryJobLastExecutionsAll, "AND j.enabled = 1")
	assert.Contains(t, queryJobCurrentExecutions, "AND j.enabled = 1")
	assert.NotContains(t, queryJobCurrentExecutionsAll, "AND j.enabled = 1")
}
