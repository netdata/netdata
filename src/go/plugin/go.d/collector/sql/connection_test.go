// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/jackc/pgx/v5"
	"github.com/microsoft/go-mssqldb/azuread"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

// Nothing listens on port 1, so a valid DSN fails to connect.
func TestCollector_ConnectionErrorsHideCredentials(t *testing.T) {
	const secret = "Synthetic5ecret"

	tests := map[string]struct {
		driver    string
		dsn       string
		cloudAuth cloudauth.Config
		wantErr   string // checked when set
	}{
		"mysql":                    {driver: driverMySQL, dsn: "netdata:" + secret + "@tcp(127.0.0.1:1)/"},
		"mysql without a slash":    {driver: driverMySQL, dsn: "netdata:" + secret + "@tcp(127.0.0.1:1)"},
		"mysql without an at sign": {driver: driverMySQL, dsn: "netdata:" + secret + "tcp(127.0.0.1:1)/"},
		"mysql without a protocol": {driver: driverMySQL, dsn: "netdata:" + secret + "/db"},
		"mysql with a pgx dsn": {
			driver: driverMySQL,
			dsn:    "user=netdata password=" + secret + " host=/var/run/postgresql",
		},
		"mysql slash in password": {driver: driverMySQL, dsn: "netdata:" + secret + "/x@tcp(127.0.0.1:1)"},
		"mysql unmatched parenthesis": {
			driver: driverMySQL,
			dsn:    "netdata:abc@(" + secret + "tcp(127.0.0.1:1)/",
		},
		"pgx url": {driver: driverPostgres, dsn: "postgres://netdata:" + secret + "@127.0.0.1:1/db"},
		"pgx url parameter": {
			driver: driverPostgres,
			dsn:    "postgres://127.0.0.1:1/db?user=netdata&password=" + secret,
		},
		"pgx invalid url": {
			driver: driverPostgres,
			dsn:    "postgres://netdata:" + secret + "%zz@127.0.0.1:1/db",
		},
		"pgx keywords": {
			driver: driverPostgres,
			dsn:    "host=127.0.0.1 port=1 user=netdata password=" + secret,
		},
		"pgx spaced keywords": {
			driver:  driverPostgres,
			dsn:     "host = 127.0.0.1 port = 1 password = " + secret + " sslmode=verify-full sslrootcert=/missing.pem",
			wantErr: "connect to pgx: invalid DSN: open /missing.pem:",
		},
		"pgx @ and / in password": {
			driver: driverPostgres,
			dsn:    "postgres://netdata:abc@" + secret + "/xyz@127.0.0.1:1/db",
		},
		"pgx @ and ? in password": {
			driver: driverPostgres,
			dsn:    "postgres://netdata:abc@" + secret + "?xyz@127.0.0.1:1/db",
		},
		"pgx space in password":    {driver: driverPostgres, dsn: "host=127.0.0.1 port=1 password=a " + secret},
		"pgx invalid keywords":     {driver: driverPostgres, dsn: "host=127.0.0.1 port=bad password=" + secret},
		"oracle":                   {driver: driverOracle, dsn: "oracle://netdata:" + secret + "@127.0.0.1:1/db"},
		"oracle invalid url":       {driver: driverOracle, dsn: "oracle://netdata:" + secret + "%zz@127.0.0.1:1/db"},
		"oracle slash in password": {driver: driverOracle, dsn: "oracle://netdata:" + secret + "/x@127.0.0.1:1/db"},
		"oracle @ and / in password": {
			driver: driverOracle,
			dsn:    "oracle://netdata:abc@" + secret + "/xyz@127.0.0.1:1/db",
		},
		"oracle @ and ? in password": {
			driver: driverOracle,
			dsn:    "oracle://netdata:abc@" + secret + "?xyz@127.0.0.1:1/db",
		},
		"sqlserver url": {driver: driverSQLServer, dsn: "sqlserver://sa:" + secret + "@127.0.0.1:1"},
		"sqlserver url parameter": {
			driver: driverSQLServer,
			dsn:    "sqlserver://127.0.0.1:1?user+id=sa&password=" + secret,
		},
		"sqlserver invalid url": {driver: driverSQLServer, dsn: "sqlserver://sa:" + secret + "%zz@127.0.0.1:1"},
		"sqlserver keywords": {
			driver: driverSQLServer,
			dsn:    "server=127.0.0.1;port=1;user id=sa;password=" + secret,
		},
		"sqlserver @ and / in password": {
			driver: driverSQLServer,
			dsn:    "sqlserver://sa:abc@" + secret + "/xyz@127.0.0.1:1",
		},
		"sqlserver @ and ? in password": {
			driver: driverSQLServer,
			dsn:    "sqlserver://sa:abc@" + secret + "?xyz@127.0.0.1:1",
		},
		"sqlserver keywords without semicolons": {
			driver: driverSQLServer,
			dsn:    "server=127.0.0.1 port=1 user id=sa password=" + secret,
		},
		"sqlserver invalid keywords": {driver: driverSQLServer, dsn: "server=127.0.0.1;port=bad;password=" + secret},
		"azuresql": {
			driver: driverAzureSQL,
			dsn:    "sqlserver://127.0.0.1:1?fedauth=ActiveDirectoryPassword&user+id=sa&password=" + secret,
		},
		"azuresql @ and / in password": {
			driver: driverAzureSQL,
			dsn:    "sqlserver://sa:abc@" + secret + "/xyz@127.0.0.1:1",
		},
		"cloud auth with @ and / in password": {
			driver:    driverSQLServer,
			dsn:       "sqlserver://sa:abc@" + secret + "/xyz@127.0.0.1:1",
			cloudAuth: azureDefaultAuth(),
		},
		"cloud auth with an invalid url": {
			driver:    driverSQLServer,
			dsn:       "sqlserver://sa:" + secret + "%zz@127.0.0.1:1",
			cloudAuth: azureDefaultAuth(),
		},
		"cloud auth with keywords": {
			driver:    driverSQLServer,
			dsn:       "server=127.0.0.1;port=1;user id=sa;password=" + secret,
			cloudAuth: azureDefaultAuth(),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Driver, c.DSN, c.CloudAuth = tc.driver, tc.dsn, tc.cloudAuth
			c.FunctionOnly = true

			err := c.Check(t.Context())

			require.Error(t, err)
			assert.NotContains(t, err.Error(), secret)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Nil(t, c.db)
		})
	}
}

// The server accepts the connection and never answers.
func TestCollector_Check_ServerDoesNotAnswer(t *testing.T) {
	tests := map[string]struct {
		driver    string
		cloudAuth cloudauth.Config
	}{
		"sqlserver":  {driver: driverSQLServer},
		"azuresql":   {driver: driverAzureSQL},
		"cloud auth": {driver: driverSQLServer, cloudAuth: azureDefaultAuth()},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0") // the system accepts the connections
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			c := New()
			c.Driver, c.CloudAuth = tc.driver, tc.cloudAuth
			c.DSN = "sqlserver://netdata:password@" + listener.Addr().String()
			c.Timeout = confopt.Duration(100 * time.Millisecond)
			c.FunctionOnly = true

			result := make(chan error, 1)
			go func() { result <- c.Check(t.Context()) }()

			select {
			case err := <-result:
				assert.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(10 * time.Second):
				assert.Fail(t, "still blocked after 10 seconds")
			}
		})
	}
}

func TestCollector_openDB_AzureSQLServer(t *testing.T) {
	c := New()
	c.Driver = driverSQLServer
	c.DSN = "sqlserver://localhost:1433?database=master"
	c.CloudAuth = azureDefaultAuth()

	db, err := c.openDB()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	assert.IsType(t, &azuread.Driver{}, db.Driver())
}

func TestCollector_AzurePostgresToken(t *testing.T) {
	tests := map[string]struct {
		token        azcore.AccessToken
		err          error
		wantPassword string
	}{
		"token replaces the password": {
			token: azcore.AccessToken{
				Token:     "aad-token",
				ExpiresOn: time.Now().Add(30 * time.Minute),
			},
			wantPassword: "aad-token",
		},
		"failed token request": {
			err:          errors.New("token failure"),
			wantPassword: "configured",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cred := tokenCredentialFunc(func() (azcore.AccessToken, error) { return tc.token, tc.err })
			provider, err := cloudauth.NewTokenProvider(cred, []string{"scope"}, time.Minute)
			require.NoError(t, err)
			c := New()
			c.azureTokenProvider = provider
			cfg, err := pgx.ParseConfig("postgres://netdata:configured@127.0.0.1:5432/postgres")
			require.NoError(t, err)

			assert.ErrorIs(t, c.setAzureToken(t.Context(), cfg), tc.err)
			assert.Equal(t, tc.wantPassword, cfg.Password)
		})
	}
}

func azureDefaultAuth() cloudauth.Config {
	return cloudauth.Config{
		Provider: cloudauth.ProviderAzureAD,
		AzureAD: &cloudauth.AzureADAuthConfig{
			Mode: cloudauth.AzureADAuthModeDefault,
		},
	}
}

type tokenCredentialFunc func() (azcore.AccessToken, error)

func (f tokenCredentialFunc) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return f()
}
