// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

func TestCollector_InitErrorsDoNotShowPassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"% in the password": "oracle://netdata:sentinel%sentinel@127.0.0.1:1521/XE",
		"/ in the password": "oracle://netdata:sentinel/sentinel@127.0.0.1:1521/XE",
		"invalid port":      "oracle://netdata:sentinel@127.0.0.1:port/XE",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.DSN = dsn

			err := c.Init(t.Context())

			assert.EqualError(t, err, "invalid oracle DSN: "+errInvalidURL.Error())
		})
	}
}

func TestCollector_ConnectionErrorsDoNotShowPasswords(t *testing.T) {
	for name, dsn := range map[string]string{
		"user password":   "oracle://netdata:sentinel@127.0.0.1:1/XE",
		"wallet password": "oracle://netdata:sentinel@127.0.0.1:1/XE?WALLET PASSWORD=sentinel",
		// go-ora takes the user name for the server, and the rest for the service name.
		"password that starts with a port": "oracle://127.0.0.1:1/sentinel@192.0.2.10:1521/XE",
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			c := New()
			c.Logger = logger.NewWithWriter(&logs)
			c.DSN = dsn
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())

			require.ErrorContains(t, err, "dial tcp 127.0.0.1:1")
			assert.NotContains(t, err.Error(), "sentinel")
			assert.Nil(t, c.Collect(t.Context()))
			assert.Contains(t, logs.String(), "dial tcp 127.0.0.1:1")
			assert.NotContains(t, logs.String(), "sentinel")
		})
	}
}
