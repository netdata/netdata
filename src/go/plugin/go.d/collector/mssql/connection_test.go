// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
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

	auths := map[string]cloudauth.Config{
		"password": {},
		"cloud auth": {
			Provider: cloudauth.ProviderAzureAD,
			AzureAD:  &cloudauth.AzureADAuthConfig{Mode: cloudauth.AzureADAuthModeDefault},
		},
	}

	for name, test := range tests {
		for authName, auth := range auths {
			if auth.IsEnabled() && !strings.HasPrefix(test.dsn, "sqlserver://") {
				continue // cloud authentication takes only a URL
			}
			t.Run(name+", "+authName, func(t *testing.T) {
				c := New()
				c.DSN = test.dsn
				c.CloudAuth = auth
				c.Timeout = confopt.Duration(time.Second)

				err := c.Init(t.Context())
				if err == nil {
					response := c.funcRouter.Handle(t.Context(), "deadlock-info", nil)
					assert.NotContains(t, response.Message, "sentinel")
					assert.Contains(t, response.Message, test.wantError)

					err = c.Check(t.Context())
				}
				require.ErrorContains(t, err, test.wantError)
				assert.NotContains(t, err.Error(), "sentinel")
			})
		}
	}
}
