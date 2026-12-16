// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"server is down": {
			dsn:       "server=127.0.0.1;port=1;user id=netdata;password=sentinel",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"spaces instead of semicolons, port": {
			dsn:       "server=127.0.0.1,1 user id=netdata password=sentinel",
			wantError: errMalformedDSN.Error(),
		},
		"spaces instead of semicolons, host": {
			dsn:       "server=127.0.0.1 user id=netdata pwd = sentinel",
			wantError: errMalformedDSN.Error(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.DSN = test.dsn

			_, err := c.openConnection(t.Context())

			require.Error(t, err)
			assert.NotContains(t, err.Error(), "sentinel")
			assert.ErrorContains(t, err, test.wantError)
		})
	}
}
