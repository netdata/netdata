// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"database/sql"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMockDB returns a server that answers only the expected queries. Its test fails when one of them is not sent.
func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	return newMatchingMockDB(t, sqlmock.QueryMatcherRegexp)
}

// newMatchingMockDB is newMockDB with another way to compare the text of a query with the expected one.
func newMatchingMockDB(t *testing.T, matcher sqlmock.QueryMatcher) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock
}
