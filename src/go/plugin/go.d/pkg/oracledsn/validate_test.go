// SPDX-License-Identifier: GPL-3.0-or-later

package oracledsn

import (
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidate(t *testing.T) {
	for name, dsn := range map[string]string{
		"user and password":          "oracle://netdata:secret@127.0.0.1:1521/XE",
		"percent-encoded characters": "oracle://netdata:p%40ss%2F%3F%23@127.0.0.1:1521/XE",
		"IPv6 address":               "oracle://netdata:secret@[::1]:1521/XE",
		"options with an @":          "oracle://netdata:secret@127.0.0.1:1521/XE?WALLET PASSWORD=a@b&TIMEOUT=5",
		"SID":                        "oracle://netdata:secret@127.0.0.1:1521/?SID=XE",
		"connect descriptor":         "oracle://netdata:secret@:0/?connStr=(DESCRIPTION=(ADDRESS=(PROTOCOL=tcp)(HOST=db)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=XE)))",
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, Validate(dsn))
		})
	}
}

func TestValidate_KeepsFileErrors(t *testing.T) {
	wallet := filepath.Join(t.TempDir(), "wallet")

	err := Validate("oracle://netdata:sentinel@127.0.0.1:1521/XE?WALLET=" + wallet)

	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.ErrorContains(t, err, wallet)
	assert.NotContains(t, err.Error(), "sentinel")
}

func TestValidate_ErrorsDoNotShowPassword(t *testing.T) {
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
		"password in the wallet path":      "oracle://netdata:1?WALLET=sentinel@127.0.0.1:1521/XE",
		"space before the wallet password": "oracle://netdata:sentinel@127.0.0.1:1521/XE?WALLET=/w WALLET PASSWORD=sentinel",
		"wallet password with &":           "oracle://netdata:sentinel@127.0.0.1:1521/XE?WALLET PASSWORD=abc&sentinel",
	} {
		t.Run(name, func(t *testing.T) {
			assert.EqualError(t, Validate(dsn), errInvalidDSN.Error())
		})
	}
}
