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
		"% in the password":                "oracle://netdata:sentinel%sentinel@127.0.0.1:1521/XE",
		"/ in the password":                "oracle://netdata:sentinel/sentinel@127.0.0.1:1521/XE",
		"@ and ? in the password":          "oracle://netdata:abc@sentinel?xyz@127.0.0.1:1521/XE",
		"? in the password":                "oracle://netdata:12?sentinel@127.0.0.1:1521/XE",
		": and / in the password":          "oracle://netdata:sentinel:1/x@127.0.0.1:1521/XE",
		"@, : and / in the password":       "oracle://netdata:abc@sentinel:/xyz@127.0.0.1:1521/XE",
		"@, : and # in the password":       "oracle://netdata:abc@sentinel:1#xyz@127.0.0.1:1521/XE",
		"@, :, /, ? and % in the password": "oracle://netdata:abc@sentinel:/x?y%@127.0.0.1:1521/XE",
		"password that starts with a port": "oracle://netdata:1/sentinel@127.0.0.1:1521/XE",
		"invalid port":                     "oracle://netdata:sentinel@127.0.0.1:port/XE",
		"no port":                          "oracle://netdata:sentinel@127.0.0.1/XE",
		"wallet password with &":           "oracle://netdata:sentinel@127.0.0.1:1521/XE?WALLET PASSWORD=abc&sentinel",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.DSN = dsn

			err := c.Init(t.Context())

			assert.EqualError(t, err, "invalid oracle DSN: "+errInvalidDSN.Error())
		})
	}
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

			err := c.Check(t.Context())

			require.ErrorContains(t, err, "dial tcp 127.0.0.1:1")
			assert.NotContains(t, err.Error(), "sentinel")
			assert.Nil(t, c.Collect(t.Context()))
			assert.Contains(t, logs.String(), "dial tcp 127.0.0.1:1")
			assert.NotContains(t, logs.String(), "sentinel")
		})
	}
}
