// SPDX-License-Identifier: GPL-3.0-or-later

package pgdsn

import (
	"database/sql/driver"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig("postgres://netdata:p%40ss@192.0.2.10:6432/app")

	require.NoError(t, err)
	assert.Equal(t, []any{"192.0.2.10", uint16(6432), "netdata", "p@ss", "app"},
		[]any{cfg.Host, cfg.Port, cfg.User, cfg.Password, cfg.Database})
}

func TestParseConfig_ErrorsDoNotShowPassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"/ in a URL password":       "postgres://netdata:sentinel/sentinel@192.0.2.10:5432/app",
		"@ and : in a URL password": "postgres://netdata:sentinel@sentinel:sentinel@192.0.2.10:5432/app",
		"% in a URL password":       "postgres://netdata:sentinel%sentinel@192.0.2.10:5432/app",
		"wrong scheme":              "postgres//netdata:sentinel:sentinel@192.0.2.10:5432/app",
		"spaces around =":           "host=192.0.2.10 user=netdata password = sentinel sslmode=bad",
		"unquoted space":            "host=192.0.2.10 user=netdata password=sentinel sentinel dbname=app",
		"escaped quote":             `host=192.0.2.10 user=netdata password='a\' sentinel' sslmode=bad`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseConfig(dsn)

			assert.EqualError(t, err, errInvalidDSN.Error())
			assert.NoError(t, errors.Unwrap(err))
		})
	}
}

func TestParseConfig_KeepsFileErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "ca.pem")

	_, err := ParseConfig("host=192.0.2.10 user=netdata password=sentinel sslmode=verify-ca sslrootcert=" + missing)

	require.ErrorIs(t, err, fs.ErrNotExist)
	assert.ErrorContains(t, err, missing)
	assert.NotContains(t, err.Error(), "sentinel")
}

func TestConnectors_ErrorsDoNotShowPassword(t *testing.T) {
	const misread = "the DSN looks malformed"
	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"server is down":           {dsn: "postgres://netdata:sentinel@127.0.0.1:1/app", wantError: "dial tcp 127.0.0.1:1"},
		"password in the host":     {dsn: "postgres://netdata:sentinel@sentinel@127.0.0.1:1/app", wantError: misread},
		"password in a next host":  {dsn: "postgres://netdata:x@127.0.0.1:1,sentinel@127.0.0.1:1/app", wantError: misread},
		"password in the database": {dsn: "postgres://127.0.0.1:1/sentinel@192.0.2.10:5432/app", wantError: misread},
		"@ and ? in the password":  {dsn: "postgres://u:x@sentinel?x@127.0.0.1:1/app?sslmode=disable", wantError: misread},
		"semicolons, host first":   {dsn: "host=127.0.0.1;user=netdata;password=sentinel", wantError: misread},
		"semicolons, user last":    {dsn: "host=127.0.0.1 port=1 user=netdata;password=sentinel", wantError: misread},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg, err := ParseConfig(test.dsn)
			require.NoError(t, err)
			fromDSN, err := OpenConnector(test.dsn)
			require.NoError(t, err)

			for _, connector := range []driver.Connector{fromDSN, SafeConnector(stdlib.GetConnector(*cfg))} {
				_, err := connector.Connect(t.Context())

				require.Error(t, err)
				assert.NotContains(t, err.Error(), "sentinel")
				assert.ErrorContains(t, err, test.wantError)
				// Collectors classify a failed connection by this type.
				var connectErr *pgconn.ConnectError
				assert.ErrorAs(t, err, &connectErr)
			}
		})
	}
}

func TestOpenConnector_ParseErrorsDoNotShowPassword(t *testing.T) {
	connector, err := OpenConnector("host=127.0.0.1 password = sentinel sslmode=bad")
	require.NoError(t, err)

	_, err = connector.Connect(t.Context())

	assert.EqualError(t, err, errInvalidDSN.Error())
}
