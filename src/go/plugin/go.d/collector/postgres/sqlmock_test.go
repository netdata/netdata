// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"bufio"
	"bytes"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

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
