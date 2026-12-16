// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"database/sql"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// columnTypes maps the type option of a column.
var columnTypes = map[string]funcapi.FieldType{
	"string":    funcapi.FieldTypeString,
	"integer":   funcapi.FieldTypeInteger,
	"float":     funcapi.FieldTypeFloat,
	"boolean":   funcapi.FieldTypeBoolean,
	"duration":  funcapi.FieldTypeDuration,
	"timestamp": funcapi.FieldTypeTimestamp,
}

// databaseTypes maps the lowercase type names that the drivers report. Any other type is
// shown as a string.
var databaseTypes = map[string]funcapi.FieldType{
	// Shared by several databases
	"bigint":    funcapi.FieldTypeInteger,
	"char":      funcapi.FieldTypeString,
	"date":      funcapi.FieldTypeTimestamp,
	"decimal":   funcapi.FieldTypeFloat,
	"float":     funcapi.FieldTypeFloat,
	"int":       funcapi.FieldTypeInteger,
	"smallint":  funcapi.FieldTypeInteger,
	"text":      funcapi.FieldTypeString,
	"time":      funcapi.FieldTypeDuration,
	"timestamp": funcapi.FieldTypeTimestamp,
	"varchar":   funcapi.FieldTypeString,

	// MySQL
	"datetime":           funcapi.FieldTypeTimestamp,
	"double":             funcapi.FieldTypeFloat,
	"mediumint":          funcapi.FieldTypeInteger,
	"tinyint":            funcapi.FieldTypeInteger,
	"unsigned bigint":    funcapi.FieldTypeInteger,
	"unsigned int":       funcapi.FieldTypeInteger,
	"unsigned mediumint": funcapi.FieldTypeInteger,
	"unsigned smallint":  funcapi.FieldTypeInteger,
	"unsigned tinyint":   funcapi.FieldTypeInteger,

	// PostgreSQL
	"bool":        funcapi.FieldTypeBoolean,
	"boolean":     funcapi.FieldTypeBoolean,
	"bpchar":      funcapi.FieldTypeString,
	"float4":      funcapi.FieldTypeFloat,
	"float8":      funcapi.FieldTypeFloat,
	"int2":        funcapi.FieldTypeInteger,
	"int4":        funcapi.FieldTypeInteger,
	"int8":        funcapi.FieldTypeInteger,
	"integer":     funcapi.FieldTypeInteger,
	"interval":    funcapi.FieldTypeDuration,
	"numeric":     funcapi.FieldTypeFloat,
	"timestamptz": funcapi.FieldTypeTimestamp,

	// SQL Server
	"bit":       funcapi.FieldTypeBoolean,
	"datetime2": funcapi.FieldTypeTimestamp,
	"nchar":     funcapi.FieldTypeString,
	"nvarchar":  funcapi.FieldTypeString,
	"real":      funcapi.FieldTypeFloat,

	// Oracle. NUMBER holds integers and decimals.
	"binary_double": funcapi.FieldTypeFloat,
	"binary_float":  funcapi.FieldTypeFloat,
	"clob":          funcapi.FieldTypeString,
	"number":        funcapi.FieldTypeFloat,
	"nvarchar2":     funcapi.FieldTypeString,
	"varchar2":      funcapi.FieldTypeString,
}

// buildColumns describes the result columns, which are known only after the query runs.
func buildColumns(columns []*sql.ColumnType, fn Config) map[string]any {
	built := make(map[string]any, len(columns))
	for i, column := range columns {
		name := column.Name()
		built[name] = buildColumn(i, name, column.DatabaseTypeName(), fn)
	}
	return built
}

func buildColumn(index int, name, databaseType string, fn Config) map[string]any {
	override := fn.Columns[name]

	column := funcapi.Column{
		Index:    index,
		Name:     name,
		Type:     fieldType(databaseType, override.Type),
		Units:    override.Units,
		Visible:  override.Visible == nil || *override.Visible,
		Sortable: override.Sortable == nil || *override.Sortable,
		Sort:     funcapi.FieldSortAscending,
	}
	if override.Tooltip != "" {
		column.Name = override.Tooltip
	}
	if name == fn.DefaultSort && fn.sortsDescending() {
		column.Sort = funcapi.FieldSortDescending
	}
	column.Filter, column.Summary = filterAndSummary(column.Type)
	column.ValueOptions.Transform = transform(column.Type)

	return column.BuildColumn()
}

func fieldType(databaseType, override string) funcapi.FieldType {
	if typ, ok := columnTypes[override]; ok {
		return typ
	}
	if typ, ok := databaseTypes[strings.ToLower(databaseType)]; ok {
		return typ
	}
	return funcapi.FieldTypeString
}

func transform(typ funcapi.FieldType) funcapi.FieldTransform {
	switch typ {
	case funcapi.FieldTypeInteger, funcapi.FieldTypeFloat:
		return funcapi.FieldTransformNumber
	case funcapi.FieldTypeDuration:
		return funcapi.FieldTransformDuration
	case funcapi.FieldTypeTimestamp:
		return funcapi.FieldTransformDatetime
	default:
		return funcapi.FieldTransformNone
	}
}

func filterAndSummary(typ funcapi.FieldType) (funcapi.FieldFilter, funcapi.FieldSummary) {
	switch typ {
	case funcapi.FieldTypeInteger, funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		return funcapi.FieldFilterRange, funcapi.FieldSummarySum
	case funcapi.FieldTypeTimestamp:
		return funcapi.FieldFilterRange, funcapi.FieldSummaryMax
	default:
		return funcapi.FieldFilterMultiselect, funcapi.FieldSummaryCount
	}
}

func normalizeValue(value any) any {
	switch v := value.(type) {
	case []byte:
		return string(v)
	case time.Time:
		return v.UnixMilli()
	case int:
		return int64(v)
	case int32:
		return int64(v)
	case float32:
		return float64(v)
	default:
		return value
	}
}
