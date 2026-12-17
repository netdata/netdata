// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A Function response shows the connection error.
func TestFuncRouter_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"DSN that does not parse":             "host=127.0.0.1 port=1 user=netdata password = sentinel sslmode=bad",
		"password read as a part of the host": "postgres://netdata:sentinel@sentinel@127.0.0.1:1/defaultdb",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Functions.DSN = dsn

			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())
			resp := c.funcRouter.Handle(t.Context(), "top-queries", nil)

			require.Equal(t, 503, resp.Status)
			require.Contains(t, resp.Message, "percent-encode special characters")
			assert.NotContains(t, resp.Message, "sentinel")
		})
	}
}
