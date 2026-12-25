// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_DelayedFunctionProbe(t *testing.T) {
	c, metrics := mockCollector(t)
	db, functions, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	busy, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer busy.Close()

	// Hold a Function's first version read until metrics have sampled the replacement server.
	functions.ExpectQuery(queryServerInfo).
		WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("16.0", 3))
	deps := functionDeps{collector: c}
	done := make(chan error, 1)
	go func() { done <- deps.EnsureServerInfo(t.Context(), db) }()
	require.Eventually(t, func() bool { return db.Stats().WaitCount > 0 }, time.Second, time.Millisecond)

	expectHadrEnabled(metrics, 0)
	expectRequiredOn(metrics, "15.0")
	expectOptional(metrics)
	expectJobInventory(metrics).WillReturnRows(jobRows())
	expectReplication(metrics)
	expectLocks(metrics)
	require.NoError(t, collectCycle(t, c, t.Context()))
	require.NoError(t, busy.Close())
	require.NoError(t, <-done)
	require.NoError(t, functions.ExpectationsWereMet())
	assert.Equal(t, 15, deps.ServerInfo().MajorVersion)
}

func TestCollector_EnsureServerInfo(t *testing.T) {
	tests := map[string]struct {
		version string
		want    serverInfo
	}{
		"SQL Server 2022": {
			version: "16.0.4265.3",
			want: serverInfo{
				version:       "16.0.4265.3",
				majorVersion:  16,
				engineEdition: 3,
			},
		},
		"version that cannot be parsed": {
			version: "invalid",
			want: serverInfo{
				version:       "invalid",
				engineEdition: 3,
			},
		},
		"empty version": {
			want: serverInfo{
				engineEdition: 3,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectQuery(queryServerInfo).
				WillReturnRows(sqlmock.NewRows([]string{"version", "engine_edition"}).AddRow(test.version, 3))
			c := New()
			assert.Zero(t, c.currentServerInfo())

			// The second call must not query again.
			for range 2 {
				require.NoError(t, c.ensureServerInfo(t.Context(), db))
				assert.Equal(t, test.want, c.currentServerInfo())
			}
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
