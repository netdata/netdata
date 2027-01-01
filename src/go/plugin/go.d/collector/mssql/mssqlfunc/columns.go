// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// valueColumn is a column with the way to get its value from a row. The value is nil when it does not apply.
type valueColumn[T any] struct {
	funcapi.ColumnMeta
	value func(T) any
}

// buildTable returns the columns and the data of a response. Rows have a severity, which gives them a color.
func buildTable[T any](columns []valueColumn[T], rows []T, severity func(T) string) (map[string]any, [][]any) {
	set := funcapi.Columns(columns, func(c valueColumn[T]) funcapi.ColumnMeta { return c.ColumnMeta })
	built := set.BuildColumns()
	built[rowOptionsColumn] = rowOptionsColumnAt(len(columns))
	data := make([][]any, len(rows))
	for i, row := range rows {
		data[i] = make([]any, 0, len(columns)+1)
		for _, column := range columns {
			data[i] = append(data[i], column.value(row))
		}
		data[i] = append(data[i], rowSeverity(severity(row)))
	}
	return built, data
}

// Severities of a row. The dashboard emphasizes the text of a notice or a warning.
const (
	severityNormal  = "normal"
	severityNotice  = "notice"
	severityWarning = "warning"
)

func rowSeverity(severity string) map[string]any {
	return map[string]any{
		"severity": severity,
	}
}

const paramSort = "__sort"

// Columns for row links and the severity of a row. The dashboard does not show them.
const (
	statementIDColumn = "statementId"
	planIDColumn      = "planId"
	rowOptionsColumn  = "rowOptions"
	rowIDColumn       = "rowId"
)

// rowOptionsColumnAt describes the column with the color of each row.
func rowOptionsColumnAt(index int) map[string]any {
	return funcapi.Column{
		Index:         index,
		Name:          rowOptionsColumn,
		Type:          funcapi.FieldTypeNone,
		Visualization: funcapi.FieldVisualRowOptions,
		Dummy:         true,
	}.BuildColumn()
}

// queryRowColumns is the number of columns that addQueryRowColumns adds.
const queryRowColumns = 4

// addQueryRowColumns adds the columns for the color, the identity, the query and the plan of each row, from index on.
// appendQueryRowValues has their values.
func addQueryRowColumns(columns map[string]any, index int) {
	columns[rowOptionsColumn] = rowOptionsColumnAt(index)
	columns[rowIDColumn] = funcapi.Column{
		Index:     index + 1,
		Name:      "Row ID",
		Type:      funcapi.FieldTypeString,
		UniqueKey: true,
		Filter:    funcapi.FieldFilterNone,
	}.BuildColumn()
	columns[statementIDColumn] = linkColumn(index+2, "Statement ID")
	columns[planIDColumn] = linkColumn(index+3, "Plan ID")
}

// appendQueryRowValues appends the values of the columns of addQueryRowColumns, in their order, to a row. The plan is
// nil when it is not known.
func appendQueryRowValues(row []any, severity, id, statement string, plan any) []any {
	return append(row, rowSeverity(severity), id, statement, plan)
}

// linkColumn describes a column that only row links use.
func linkColumn(index int, name string) map[string]any {
	return funcapi.Column{
		Index: index,
		Name:  name,
		Type:  funcapi.FieldTypeString,
		Dummy: true,
	}.BuildColumn()
}

func textColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Sortable:  true,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}
}

// noteColumnMeta describes the column that explains the query of a row. It has no filter and no sort, because the text
// has numbers.
func noteColumnMeta(tooltip string) funcapi.ColumnMeta {
	note := textColumnMeta("Note", tooltip)
	note.Wrap = true
	note.Sortable, note.Filter = false, funcapi.FieldFilterNone
	return note
}

func countColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeInteger,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}
}

// durationColumnMeta describes a column with milliseconds.
func durationColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:          name,
		Tooltip:       tooltip,
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		Transform:     funcapi.FieldTransformDuration,
		DecimalPoints: 2,
		Sort:          funcapi.FieldSortDescending,
		Sortable:      true,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}
}

func timeColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeTimestamp,
		Transform: funcapi.FieldTransformDatetime,
		Sort:      funcapi.FieldSortDescending,
		Sortable:  true,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}
}

func queryColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformSQL,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		FullWidth: true,
	}
}

// keyColumnMeta describes the column that identifies a row.
func keyColumnMeta(name, tooltip string) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      name,
		Tooltip:   tooltip,
		Type:      funcapi.FieldTypeString,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterNone,
		UniqueKey: true,
	}
}

func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func optionalTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}
