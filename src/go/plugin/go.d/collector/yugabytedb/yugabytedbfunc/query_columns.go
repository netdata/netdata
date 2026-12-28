// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"database/sql"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const maxQueryTextLength = 4096

// queryColumn is a table column and the SQL expression of its values. Name is also the alias in the SQL query.
type queryColumn struct {
	funcapi.ColumnMeta

	sqlExpr string

	sortOpt     bool   // the sort dropdown offers the column
	sortLbl     string // its label there
	defaultSort bool
}

// funcapi.SortableColumn interface implementation.
func (c queryColumn) IsSortOption() bool  { return c.sortOpt }
func (c queryColumn) SortLabel() string   { return c.sortLbl }
func (c queryColumn) IsDefaultSort() bool { return c.defaultSort }
func (c queryColumn) ColumnName() string  { return c.Name }
func (c queryColumn) SortColumn() string  { return "" }

// resolveSortColumn returns the requested column if it is a sort option, and the default one otherwise. The result goes
// into the SQL text, so it is never the requested string itself.
func resolveSortColumn(columns []queryColumn, requested string) string {
	var fallback string
	for _, col := range columns {
		if !col.sortOpt {
			continue
		}
		if col.Name == requested {
			return col.Name
		}
		if fallback == "" || col.defaultSort {
			fallback = col.Name
		}
	}
	return fallback
}

func scanRows(rows *sql.Rows, columns []queryColumn) ([][]any, error) {
	dest := newScanDest(columns)
	data := make([][]any, 0)
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("row scan failed: %w", err)
		}
		data = append(data, rowValues(dest, columns))
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration error: %w", err)
	}
	return data, nil
}

func newScanDest(columns []queryColumn) []any {
	dest := make([]any, len(columns))
	for i, col := range columns {
		switch col.Type {
		case funcapi.FieldTypeInteger:
			dest[i] = new(sql.NullInt64)
		case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
			dest[i] = new(sql.NullFloat64)
		default:
			dest[i] = new(sql.NullString)
		}
	}
	return dest
}

// rowValues copies a scanned row. NULL becomes an empty string or 0.
func rowValues(dest []any, columns []queryColumn) []any {
	row := make([]any, len(dest))
	for i, value := range dest {
		switch value := value.(type) {
		case *sql.NullInt64:
			row[i] = value.Int64
		case *sql.NullFloat64:
			row[i] = value.Float64
		case *sql.NullString:
			text := value.String
			if columns[i].Transform == funcapi.FieldTransformSQL {
				text = strmutil.TruncateText(text, maxQueryTextLength)
			}
			row[i] = text
		}
	}
	return row
}
