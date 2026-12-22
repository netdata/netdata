// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
