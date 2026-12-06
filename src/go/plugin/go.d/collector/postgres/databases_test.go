// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSecondaryDatabaseRemoval(t *testing.T) {
	tests := map[string]func(*testing.T, *Collector, sqlmock.Sqlmock){
		"database is no longer visible": func(t *testing.T, c *Collector, primaryMock sqlmock.Sqlmock) {
			primaryMock.ExpectQuery(regexp.QuoteMeta(queryConnectableDatabases())).
				WillReturnRows(sqlmock.NewRows([]string{"datname"}))
			require.NoError(t, c.refreshSecondaryDatabases(c.now()))
		},
		"collector is cleaned up": func(t *testing.T, c *Collector, primaryMock sqlmock.Sqlmock) {
			primaryMock.ExpectClose()
			c.Cleanup(t.Context())
		},
	}
	for name, remove := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			primary, primaryMock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = primary.Close() })
			c.db = primary
			secondary, secondaryMock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = secondary.Close() })
			c.secondaryDBs["shop"] = &secondaryDB{db: secondary}
			c.secondaryDBs["waiting"] = &secondaryDB{}
			c.relationsFor(secondary)
			secondaryMock.ExpectClose()

			remove(t, c, primaryMock)
			assert.Empty(t, c.secondaryDBs)
			assert.NotContains(t, c.relations, secondary)
			assert.ErrorContains(t, secondary.PingContext(t.Context()), "database is closed")
			assert.NoError(t, primaryMock.ExpectationsWereMet())
			assert.NoError(t, secondaryMock.ExpectationsWereMet())
		})
	}
}
