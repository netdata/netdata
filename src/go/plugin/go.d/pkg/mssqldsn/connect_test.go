// SPDX-License-Identifier: GPL-3.0-or-later

package mssqldsn

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/go-mssqldb/azuread"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth/sqladapter"
)

func TestOpenConnector_ErrorsDoNotShowPassword(t *testing.T) {
	const malformed = "the DSN looks malformed"

	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"server is down": {
			dsn:       "server=127.0.0.1;port=1;user id=netdata;password=sentinel",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"server is down, URL": {
			dsn:       "sqlserver://netdata:sentinel@127.0.0.1:1?database=master",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"server is down, @ in the user name": {
			dsn:       "sqlserver://netdata@example:sentinel@127.0.0.1:1?database=master",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"server is down, @ in the parameters": {
			dsn:       "sqlserver://127.0.0.1:1?user id=netdata@example&password=@sentinel&app+name=a@b",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"server is down, special characters percent-encoded": {
			dsn:       "sqlserver://netdata:abc%40sentinel%3Fxyz%2F@127.0.0.1:1/?database=my%40db",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"server is down, IPv6": {
			dsn:       "sqlserver://netdata:sentinel@[::1]:1?database=master",
			wantError: "dial tcp [::1]:1",
		},
		"server is down, = in the password": {
			dsn:       "server=127.0.0.1;port=1;user id=netdata;password=sentinel==",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"server is down, = in the password, URL": {
			dsn:       "sqlserver://127.0.0.1:1?user id=netdata&password=sentinel==",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"spaces instead of semicolons, comma in the password": {
			dsn:       "server=127.0.0.1 user id=netdata password=abc,sentinel",
			wantError: malformed,
		},
		"spaces instead of semicolons, database": {
			dsn:       "server=127.0.0.1;port=1;database=master password=sentinel",
			wantError: malformed,
		},
		"no @ after the password": {
			dsn:       "sqlserver://netdata:sentinel127.0.0.1:1",
			wantError: malformed,
		},
		": instead of @ after the password": {
			dsn:       "sqlserver://netdata:abc@sentinel:127.0.0.1:1?database=master",
			wantError: malformed,
		},
		"spaces instead of semicolons, port": {
			dsn:       "server=127.0.0.1,1 user id=netdata password=sentinel",
			wantError: malformed,
		},
		"spaces instead of semicolons, host": {
			dsn:       "server=127.0.0.1 user id=netdata pwd = sentinel",
			wantError: malformed,
		},
		"@ and ? in the password": {
			dsn:       "sqlserver://netdata:abc@sentinel?xyz@127.0.0.1:1?database=master",
			wantError: malformed,
		},
		"@, ? and = in the password": {
			dsn:       "sqlserver://netdata:abc@sentinel?x=yz@127.0.0.1:1",
			wantError: malformed,
		},
		"@ and / in the password": {
			dsn:       "sqlserver://netdata:abc@sentinel/xyz@127.0.0.1:1",
			wantError: malformed,
		},
		"@ and # in the password": {
			dsn:       "sqlserver://netdata:abc@sentinel#xyz@127.0.0.1:1",
			wantError: malformed,
		},
		"password that starts with /": {
			dsn:       "sqlserver://netdata:/sentinel@127.0.0.1:1",
			wantError: malformed,
		},
		"password that starts with @/": {
			dsn:       "sqlserver://netdata:@/sentinel@127.0.0.1:1",
			wantError: malformed,
		},
	}

	modes := map[string]struct {
		driverName string
		auth       cloudauth.Config
	}{
		"sqlserver":  {driverName: sqladapter.MSSQLDriverName},
		"azuresql":   {driverName: sqladapter.MSSQLAzureDriverName},
		"cloud auth": {driverName: sqladapter.MSSQLDriverName, auth: azureADAuth()},
	}

	for name, test := range tests {
		for modeName, mode := range modes {
			if mode.auth.IsEnabled() && !strings.HasPrefix(test.dsn, "sqlserver://") {
				continue // cloud authentication takes only a URL
			}
			t.Run(name+", "+modeName, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()

				connector, err := OpenConnector(mode.driverName, test.dsn, mode.auth)
				if err == nil {
					_, err = connector.Connect(ctx)
				}

				require.ErrorContains(t, err, test.wantError)
				assert.NotContains(t, err.Error(), "sentinel")
			})
		}
	}
}

func TestOpenConnector_CloudAuth(t *testing.T) {
	connector, err := OpenConnector(
		sqladapter.MSSQLDriverName, "sqlserver://localhost:1433?database=master", azureADAuth())

	require.NoError(t, err)
	assert.IsType(t, &azuread.Driver{}, connector.Driver())
	azure, ok := connector.(safeConnector).Connector.(azureConnector)
	require.True(t, ok)
	assert.Contains(t, azure.dsn, "fedauth=ActiveDirectoryDefault")
}

func TestOpenConnector_CloudAuthNeedsURL(t *testing.T) {
	_, err := OpenConnector(sqladapter.MSSQLDriverName, "server=localhost;password=sentinel", azureADAuth())

	require.ErrorContains(t, err, "add cloud_auth to the DSN")
	assert.NotContains(t, err.Error(), "sentinel")
}

func azureADAuth() cloudauth.Config {
	return cloudauth.Config{
		Provider: cloudauth.ProviderAzureAD,
		AzureAD:  &cloudauth.AzureADAuthConfig{Mode: cloudauth.AzureADAuthModeDefault},
	}
}
