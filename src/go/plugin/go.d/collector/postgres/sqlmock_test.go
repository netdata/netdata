// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"bufio"
	"bytes"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// newMock returns a mock database that matches queries by exact text in the expected order and accepts oid arrays; it
// closes with the test.
func newMock(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(
		sqlmock.QueryMatcherOption(strictQueryMatcher(t)),
		sqlmock.ValueConverterOption(oidArrayConverter{}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db, mock
}

// strictQueryMatcher fails the test when a query is not the next expected one. The collector logs a failing collection
// query and tries it again later instead of failing the cycle, so the error sqlmock returns for an unplanned query
// would otherwise go unnoticed. sqlmock rejects a query after the last expectation without calling the matcher: a test
// that must catch that checks the collector's failed queries (c.queries.backoff), as failureHarness.collect does.
func strictQueryMatcher(t *testing.T) sqlmock.QueryMatcher {
	return sqlmock.QueryMatcherFunc(func(expectedSQL, actualSQL string) error {
		err := sqlmock.QueryMatcherEqual.Match(expectedSQL, actualSQL)
		if err != nil {
			t.Errorf("unplanned query: %v", err)
		}
		return err
	})
}

func mockExpect(t *testing.T, mock sqlmock.Sqlmock, query string, rows []byte) {
	mock.ExpectQuery(query).WillReturnRows(mustMockRows(t, rows)).RowsWillBeClosed()
}

func mockExpectErr(mock sqlmock.Sqlmock, query string) {
	mock.ExpectQuery(query).WillReturnError(errors.New("mock error"))
}

func mustMockRows(t *testing.T, data []byte) *sqlmock.Rows {
	rows, err := prepareMockRows(data)
	require.NoError(t, err)
	return rows
}

func prepareMockRows(data []byte) (*sqlmock.Rows, error) {
	cols, cells, err := parseMockTable(data)
	if err != nil {
		return nil, err
	}
	rows := sqlmock.NewRows(cols)
	for _, row := range cells {
		values := make([]driver.Value, len(row))
		for i, v := range row {
			values[i] = v
		}
		rows.AddRow(values...)
	}
	return rows, nil
}

// parseMockTable splits psql's aligned output into column names and cell text.
func parseMockTable(data []byte) ([]string, [][]string, error) {
	sc := bufio.NewScanner(bytes.NewReader(data))

	var cols []string
	var rows [][]string

	for sc.Scan() {
		s := strings.TrimSpace(sc.Text())
		if s == "" || strings.HasPrefix(s, "---") {
			continue
		}

		parts := strings.Split(s, "|")
		for i, v := range parts {
			parts[i] = strings.TrimSpace(v)
		}

		if cols == nil {
			cols = parts
			continue
		}

		if len(parts) != len(cols) {
			return nil, nil, fmt.Errorf("parseMockTable(): columns != values (%d/%d)", len(cols), len(parts))
		}
		rows = append(rows, parts)
	}

	if cols == nil {
		return nil, nil, errors.New("parseMockTable(): no header")
	}

	return cols, rows, nil
}

// pgx accepts oid arrays; sqlmock's default database/sql converter does not.
type oidArrayConverter struct{}

func (oidArrayConverter) ConvertValue(v any) (driver.Value, error) {
	if _, ok := v.([]uint32); ok {
		return v, nil
	}
	return driver.DefaultParameterConverter.ConvertValue(v)
}
