// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

const passwordSentinel = "sentinel"

// The driver prints a part of the password when the DSN is malformed, so each half of the password is a sentinel.
func TestCollector_ConnectionErrorsDoNotShowPassword(t *testing.T) {
	tests := map[string]struct {
		dsn       string
		wantError string
	}{
		"server is down": {
			dsn:       "stats:sentinel/sentinel@tcp(127.0.0.1:1)/",
			wantError: "dial tcp 127.0.0.1:1",
		},
		"no slash before the database": {
			dsn:       "stats:sentinel/sentinel@tcp(127.0.0.1:1)",
			wantError: "invalid DSN",
		},
		"no @ after the password": {
			dsn:       "stats:sentinel(127.0.0.1:1)/",
			wantError: "invalid DSN",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, logs := newCollectorWithLogs(t)
			c.DSN = test.dsn
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())

			require.Error(t, err)
			assert.NotContains(t, err.Error(), passwordSentinel)
			assert.ErrorContains(t, err, test.wantError)
			err = c.Collect(t.Context())
			require.ErrorContains(t, err, test.wantError)
			assert.NotContains(t, err.Error(), passwordSentinel)
			assert.NotContains(t, logs.String(), passwordSentinel)
		})
	}
}

func TestCollector_CleanupErrorDoesNotShowPassword(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	mock.ExpectClose().WillReturnError(errors.New("close failed"))
	c, logs := newCollectorWithLogs(t)
	c.DSN = "stats:sentinel@tcp(127.0.0.1:1)/"
	c.db = db

	c.Cleanup(t.Context())

	assert.Contains(t, logs.String(), "close failed")
	assert.NotContains(t, logs.String(), passwordSentinel)
}

func newCollectorWithLogs(t *testing.T) (*Collector, *bytes.Buffer) {
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })
	c := New()
	var logs bytes.Buffer
	c.Logger = logger.NewWithWriter(&logs)
	return c, &logs
}
