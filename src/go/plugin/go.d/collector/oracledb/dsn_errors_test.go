// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

func TestCollector_InitErrorDoesNotShowPassword(t *testing.T) {
	c := New()
	c.DSN = "oracle://netdata:abc@sentinel/xyz@127.0.0.1:1521/XE"

	err := c.Init(t.Context())

	require.ErrorContains(t, err, "invalid oracle DSN")
	assert.NotContains(t, err.Error(), "sentinel")
}

func TestCollector_ConnectionErrorsDoNotShowPasswords(t *testing.T) {
	for name, dsn := range map[string]string{
		"user password":            "oracle://netdata:sentinel@127.0.0.1:1/XE",
		"wallet password":          "oracle://netdata:sentinel@127.0.0.1:1/XE?WALLET PASSWORD=sentinel",
		"percent-encoded password": "oracle://netdata:abc%40sentinel%3A%2Fxyz@127.0.0.1:1/XE",
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := New()
			c.Logger = logger.NewWithWriter(&logs)
			c.DSN = dsn
			require.NoError(t, c.Init(t.Context()))

			defer c.Cleanup(t.Context())
			err := c.Check(t.Context())

			require.ErrorContains(t, err, "dial tcp 127.0.0.1:1")
			assert.NotContains(t, err.Error(), "sentinel")
			err = collectCycle(c, t.Context())
			require.ErrorContains(t, err, "dial tcp 127.0.0.1:1")
			assert.NotContains(t, err.Error(), "sentinel")
			assert.NotContains(t, logs.String(), "sentinel")
		})
	}
}
