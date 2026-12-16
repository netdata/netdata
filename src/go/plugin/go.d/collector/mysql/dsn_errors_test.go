// SPDX-License-Identifier: GPL-3.0-or-later

package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The driver takes a part of the password for the network and prints it.
func TestCollector_InitErrorsDoNotShowPassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"no slash before the database": "netdata:sentinel/sentinel@tcp(127.0.0.1:3306)",
		"no @ after the password":      "netdata:sentinel(127.0.0.1:3306)/",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.DSN = dsn

			err := c.Init(t.Context())

			require.ErrorContains(t, err, "error on parsing DSN: invalid DSN")
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}
