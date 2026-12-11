// SPDX-License-Identifier: GPL-3.0-or-later

package samplefunc

import "github.com/netdata/netdata/go/plugins/pkg/funcapi"

func Columns(columns ...funcapi.ColumnMeta) map[string]any {
	return funcapi.Columns(columns, func(column funcapi.ColumnMeta) funcapi.ColumnMeta {
		return column
	}).BuildColumns()
}

func TextColumn(id, title string) funcapi.ColumnMeta {
	return visibleColumn(id, title, funcapi.FieldTypeString, funcapi.FieldFilterMultiselect)
}

func IntegerColumn(id, title string) funcapi.ColumnMeta {
	return visibleColumn(id, title, funcapi.FieldTypeInteger, funcapi.FieldFilterRange)
}

func CountColumn(id, title string) funcapi.ColumnMeta {
	column := IntegerColumn(id, title)
	column.Summary = funcapi.FieldSummarySum
	column.Sort = funcapi.FieldSortDescending
	return column
}

func TimestampColumn(
	id, title string, transform funcapi.FieldTransform, summary funcapi.FieldSummary, sort funcapi.FieldSort,
) funcapi.ColumnMeta {
	column := visibleColumn(id, title, funcapi.FieldTypeTimestamp, funcapi.FieldFilterRange)
	column.Transform = transform
	column.Summary = summary
	column.Sort = sort
	return column
}

func RowIDColumn() funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:      "id",
		Tooltip:   "Row ID",
		Type:      funcapi.FieldTypeString,
		UniqueKey: true,
	}
}

func visibleColumn(id, title string, typ funcapi.FieldType, filter funcapi.FieldFilter) funcapi.ColumnMeta {
	return funcapi.ColumnMeta{
		Name:     id,
		Tooltip:  title,
		Type:     typ,
		Filter:   filter,
		Visible:  true,
		Sortable: true,
	}
}
