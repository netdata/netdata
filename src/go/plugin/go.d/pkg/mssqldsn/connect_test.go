// SPDX-License-Identifier: GPL-3.0-or-later

package mssqldsn

import (
	"cmp"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/microsoft/go-mssqldb/azuread"
	"github.com/microsoft/go-mssqldb/msdsn"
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
		AzureAD: &cloudauth.AzureADAuthConfig{
			Mode: cloudauth.AzureADAuthModeDefault,
		},
	}
}

func TestWithAppName(t *testing.T) {
	tests := map[string]struct {
		dsn, want string
	}{
		"URL": {
			dsn:  "sqlserver://netdata:secret@127.0.0.1:1433",
			want: "sqlserver://netdata:secret@127.0.0.1:1433?app+name=Netdata",
		},
		"URL with parameters": {
			dsn:  "sqlserver://netdata:abc%40secret@127.0.0.1/SQL2022?database=my%40db&encrypt=disable",
			want: "sqlserver://netdata:abc%40secret@127.0.0.1/SQL2022?database=my%40db&encrypt=disable&app+name=Netdata",
		},
		"URL with a name": {
			dsn: "sqlserver://netdata:secret@127.0.0.1?app name=monitoring",
		},
		"ADO": {
			dsn:  "server=127.0.0.1;user id=netdata;password=secret==",
			want: "server=127.0.0.1;user id=netdata;password=secret==;app name=Netdata",
		},
		"ADO that ends with a semicolon": {
			dsn:  "server=127.0.0.1;user id=netdata;password=secret;",
			want: "server=127.0.0.1;user id=netdata;password=secret;;app name=Netdata",
		},
		"ADO with a synonym": {
			dsn: "Server=127.0.0.1;User ID=netdata;Password=secret;Application Name=monitoring",
		},
		"ODBC": {
			dsn:  "odbc:server=127.0.0.1;user id=netdata;password={sec;ret}",
			want: "odbc:server=127.0.0.1;user id=netdata;password={sec;ret};app name=Netdata",
		},
		"ODBC with an open brace": {
			dsn: "odbc:server=127.0.0.1;user id=netdata;password={secret",
		},
		"malformed": {
			dsn: "server=127.0.0.1 user id=netdata password=secret",
		},
		"invalid": {
			dsn: "sqlserver://netdata:secret@127.0.0.1:port",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			want := cmp.Or(test.want, test.dsn)
			got := WithAppName(test.dsn, "Netdata")
			assert.Equal(t, want, got)
			if test.want == "" {
				return
			}
			before, err := msdsn.Parse(test.dsn)
			require.NoError(t, err)
			after, err := msdsn.Parse(got)
			require.NoError(t, err)
			assert.Equal(t, "Netdata", after.AppName)
			assert.Equal(
				t,
				[]any{before.Host, before.Port, before.Instance, before.Database, before.User, before.Password},
				[]any{after.Host, after.Port, after.Instance, after.Database, after.User, after.Password},
			)
		})
	}
}
