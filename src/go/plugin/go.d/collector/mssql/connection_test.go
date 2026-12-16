// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"server is down": {
			dsn:       "sqlserver://netdata:sentinel@127.0.0.1:1?database=master",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"malformed DSN": {
			dsn:       "sqlserver://netdata:abc@sentinel/xyz@127.0.0.1:1",
			wantError: "the DSN looks malformed",
		},
	}

	auths := map[string]func(*Config){
		"password":   func(*Config) {},
		"cloud auth": useDefaultAzureAD,
	}

	for name, test := range tests {
		for authName, setAuth := range auths {
			t.Run(name+", "+authName, func(t *testing.T) {
				c := New()
				defer c.Cleanup(t.Context())
				c.DSN = test.dsn
				c.Timeout = confopt.Duration(time.Second)
				setAuth(&c.Config)
				require.NoError(t, c.Init(t.Context()))

				response := c.funcRouter.Handle(t.Context(), "deadlock-info", nil)
				assert.NotContains(t, response.Message, "sentinel")
				assert.Contains(t, response.Message, test.wantError)

				err := c.Check(t.Context())
				require.ErrorContains(t, err, test.wantError)
				assert.NotContains(t, err.Error(), "sentinel")
			})
		}
	}
}
