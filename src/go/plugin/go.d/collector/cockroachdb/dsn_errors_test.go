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

			err := newFuncRouter(c).ensureDB(t.Context())

			require.ErrorContains(t, err, "percent-encode special characters")
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}
