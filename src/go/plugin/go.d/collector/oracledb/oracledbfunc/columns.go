// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const maxQueryTextLength = 4096

// queryColumn is a table column and the SQL expression of its values. Name is also the alias in the SQL query.
type queryColumn struct {
	funcapi.ColumnMeta

	selectExpr     string // the column name when empty
	sortOption     bool   // the sort dropdown offers the column
	sortLabel      string // its label there
	defaultSort    bool
	requiresColumn string // the view column it reads, when the view may lack it; the table then omits the column
}

// funcapi.SortableColumn interface implementation for queryColumn.
func (c queryColumn) IsSortOption() bool  { return c.sortOption }
func (c queryColumn) SortLabel() string   { return c.sortLabel }
func (c queryColumn) IsDefaultSort() bool { return c.defaultSort }
func (c queryColumn) ColumnName() string  { return c.Name }
func (c queryColumn) SortColumn() string  { return "" }

func columnSet(cols []queryColumn) funcapi.ColumnSet[queryColumn] {
	return funcapi.Columns(cols, func(c queryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// resolveSortColumn returns the requested column if it is a sort option, else the default one. The result goes into the
// SQL text, so it is never the requested string itself.
func resolveSortColumn(cols []queryColumn, requested string) string {
	for _, col := range cols {
		if col.IsSortOption() && col.Name == requested {
			return col.Name
		}
	}
	for _, col := range cols {
		if col.IsDefaultSort() {
			return col.Name
		}
	}
	for _, col := range cols {
		if col.IsSortOption() {
			return col.Name
		}
	}
	return ""
}

func buildSelectClause(cols []queryColumn) string {
	parts := make([]string, 0, len(cols))
	for _, col := range cols {
		expr := col.selectExpr
		if expr == "" {
			expr = col.Name
		}
		parts = append(parts, fmt.Sprintf("%s AS %s", expr, col.Name))
	}
	return strings.Join(parts, ", ")
}

func scanRows(rows *sql.Rows, cols []queryColumn) ([][]any, error) {
	specs := make([]sqlquery.ScanColumnSpec, len(cols))
	for i, col := range cols {
		switch col.Type {
		case funcapi.FieldTypeString:
			specs[i].Type = sqlquery.ScanValueString
			if col.Name == "query" {
				specs[i].Transform = func(value any) any {
					return strmutil.TruncateText(value.(string), maxQueryTextLength)
				}
			}
		case funcapi.FieldTypeInteger:
			specs[i].Type = sqlquery.ScanValueInteger
		case funcapi.FieldTypeDuration:
			specs[i].Type = sqlquery.ScanValueFloat
		default:
			specs[i].Type = sqlquery.ScanValueDiscard
		}
	}
	data, err := sqlquery.ScanTypedRows(rows, specs)
	if err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration error: %w", err)
	}
	return data, nil
}
