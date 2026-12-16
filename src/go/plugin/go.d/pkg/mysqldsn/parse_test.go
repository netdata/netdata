// SPDX-License-Identifier: GPL-3.0-or-later

package mysqldsn

import (
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	for name, dsn := range map[string]string{
		"tcp":                      "netdata:pass@tcp(192.0.2.10:3306)/",
		"tcp6":                     "netdata:pass@tcp6([2001:db8::1]:3306)/",
		"unix socket":              "netdata@unix(/run/mysqld/mysqld.sock)/",
		"no address":               "netdata@/",
		"database and parameters":  "netdata:pass@tcp(192.0.2.10:3306)/app?timeout=5s&tls=skip-verify",
		"password with @, / and ?": "netdata:p@s/s?@tcp(192.0.2.10:3306)/app?timeout=5s",
		"password with ( and )":    "netdata:p(s)s@tcp(192.0.2.10:3306)/",
	} {
		t.Run(name, func(t *testing.T) {
			want, err := mysql.ParseDSN(dsn)
			require.NoError(t, err)

			got, err := Parse(dsn)

			require.NoError(t, err)
			assert.Equal(t, want.FormatDSN(), got.FormatDSN())
		})
	}
}

// Each part of the password is a sentinel, because the driver prints a part of it.
func TestParse_ErrorsDoNotShowPassword(t *testing.T) {
	const invalid = "invalid DSN, expected"
	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"no slash":                {dsn: "netdata:sentinel/sentinel@tcp(192.0.2.10:3306)", wantError: invalid},
		"no slash, bad escape":    {dsn: "netdata:sentinel/sentinel%zz@tcp(192.0.2.10:3306)", wantError: invalid},
		"no slash, bad parameter": {dsn: "netdata:x/sentinel?timeout=sentinel@tcp(192.0.2.10)", wantError: invalid},
		"no @":                    {dsn: "netdata:sentinel(192.0.2.10:3306)/", wantError: invalid},
		"no @, @( in password":    {dsn: "netdata:x@(sentinel(192.0.2.10:3306)/", wantError: invalid},
		"no server":               {dsn: "netdata:sentinel/", wantError: invalid},
		"no network":              {dsn: "netdata:sentinel@192.0.2.10:3306/", wantError: invalid},
		"unknown TLS configuration": {
			dsn:       "netdata:sentinel@tcp(192.0.2.10:3306)/?tls=custom",
			wantError: "invalid DSN parameters: invalid value / unknown config name: custom",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := Parse(test.dsn)

			require.ErrorContains(t, err, test.wantError)
			assert.NotContains(t, err.Error(), "sentinel")
		})
	}
}
