// SPDX-License-Identifier: GPL-3.0-or-later

package mysql

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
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

// With "@/" in the password and no slash before the database, the driver takes the rest of the password for the database.
func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	var logs bytes.Buffer
	c := New()
	c.Logger = logger.NewWithWriter(&logs)
	c.DSN = "netdata:abc@/sentinel@tcp(127.0.0.1:1)"
	require.NoError(t, c.Init(t.Context()))

	err := c.Check(t.Context())
	c.Cleanup(t.Context())

	require.Error(t, err)
	assert.NotContains(t, err.Error(), "sentinel")
	assert.NotContains(t, logs.String(), "sentinel")
}
