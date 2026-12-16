// SPDX-License-Identifier: GPL-3.0-or-later

package sqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Deps keeps connection ownership and shutdown coordination in the SQL job.
type Deps interface {
	AcquireDB() (db *sql.DB, shutdown context.Context, release func())
	Warningf(format string, args ...any)
}

type funcTable struct {
	deps      Deps
	functions []Config
	timeout   time.Duration
}

func New(deps Deps, functions []Config, timeout time.Duration) funcapi.MethodHandler {
	return &funcTable{
		deps:      deps,
		functions: functions,
		timeout:   timeout,
	}
}

func Methods(jobName string, functions []Config) []funcapi.FunctionConfig {
	methods := make([]funcapi.FunctionConfig, 0, len(functions))
	for _, fn := range functions {
		// Method ID format: "jobName:functionID" (e.g., "postgres_test:active-queries")
		// Full function name will be: "sql:postgres_test:active-queries"
		methodID := jobName + ":" + fn.ID

		methodName := fn.derivedName()
		help := fn.Description
		if help == "" {
			help = "Execute SQL query: " + fn.ID
		}

		methods = append(methods, funcapi.FunctionConfig{
			ID:           methodID,
			Name:         methodName,
			Help:         help,
			UpdateEvery:  10,
			RequireCloud: true,
		})
	}

	return methods
}

func (f *funcTable) Cleanup(context.Context) {
	// No-op: DB connection managed by collector
}

func (f *funcTable) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	// Each function is now a separate method endpoint, no __function selector needed
	return nil, nil
}

func (f *funcTable) Handle(
	ctx context.Context,
	method string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	db, shutdown, release := f.deps.AcquireDB()
	defer release()
	if shutdown.Err() != nil {
		return funcapi.ErrorResponse(503, "collector is shutting down")
	}
	if db == nil {
		return funcapi.ErrorResponse(503, "database connection not initialized")
	}

	// Method format is "jobName:functionID" (e.g., "postgres_test:active-queries")
	// Extract the functionID part after the last colon
	functionID := method
	if idx := strings.LastIndex(method, ":"); idx != -1 {
		functionID = method[idx+1:]
	}

	funcCfg := f.findFunction(functionID)
	if funcCfg == nil {
		return funcapi.ErrorResponse(404, "unknown function: %s", functionID)
	}

	queryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(shutdown, cancel)
	defer stop()

	return f.executeFunction(queryCtx, db, funcCfg)
}

func (f *funcTable) findFunction(id string) *Config {
	for i := range f.functions {
		if f.functions[i].ID == id {
			return &f.functions[i]
		}
	}
	return nil
}

func (f *funcTable) executeFunction(ctx context.Context, db *sql.DB, cfg *Config) *funcapi.FunctionResponse {
	timeout := f.timeout
	if cfg.Timeout.Duration() > 0 {
		timeout = cfg.Timeout.Duration()
	}
	queryCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	rows, err := db.QueryContext(queryCtx, cfg.Query)
	if err != nil {
		if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timeout after %v", timeout)
		}
		return funcapi.ErrorResponse(500, "query failed: %v", err)
	}
	defer rows.Close()

	colTypes, err := rows.ColumnTypes()
	if err != nil {
		return funcapi.ErrorResponse(500, "failed to get column types: %v", err)
	}

	sortDesc := cfg.DefaultSortDesc == nil || *cfg.DefaultSortDesc
	columns := f.buildColumnMetadata(colTypes, cfg.Columns, cfg.DefaultSort, sortDesc)

	limit := cfg.Limit
	if limit <= 0 {
		limit = defaultFunctionLimit
	}
	if limit > maxFunctionLimit {
		limit = maxFunctionLimit
	}

	data := make([][]any, 0, limit)
	for rows.Next() && len(data) < limit {
		row, err := f.scanRow(rows, len(colTypes))
		if err != nil {
			f.deps.Warningf("scan row failed: %v", err)
			continue
		}
		data = append(data, row)
	}

	if err := rows.Err(); err != nil {
		if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timeout during iteration")
		}
		return funcapi.ErrorResponse(500, "row iteration failed: %v", err)
	}

	defaultSort := cfg.DefaultSort
	if defaultSort != "" {
		found := false
		for _, ct := range colTypes {
			if ct.Name() == defaultSort {
				found = true
				break
			}
		}
		if !found {
			f.deps.Warningf("function %q: default_sort column %q not in query results", cfg.ID, defaultSort)
			defaultSort = ""
		}
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              cfg.Description,
		Columns:           columns,
		Data:              data,
		DefaultSortColumn: defaultSort,
	}
}

func (f *funcTable) scanRow(rows *sql.Rows, numCols int) ([]any, error) {
	values := make([]any, numCols)
	ptrs := make([]any, numCols)
	for i := range values {
		ptrs[i] = &values[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		return nil, err
	}

	for i, v := range values {
		values[i] = normalizeValue(v)
	}
	return values, nil
}

func normalizeValue(v any) any {
	if v == nil {
		return nil
	}
	switch val := v.(type) {
	case []byte:
		return string(val)
	case time.Time:
		return val.UnixMilli()
	case int:
		return int64(val)
	case int32:
		return int64(val)
	case float32:
		return float64(val)
	default:
		return v
	}
}

// typeMapping maps database type names to funcapi field types.
// Covers MySQL, PostgreSQL (pgx), SQL Server, and Oracle drivers.
var typeMapping = map[string]funcapi.FieldType{
	// MySQL (uppercase)
	"INT":       funcapi.FieldTypeInteger,
	"BIGINT":    funcapi.FieldTypeInteger,
	"TINYINT":   funcapi.FieldTypeInteger,
	"SMALLINT":  funcapi.FieldTypeInteger,
	"MEDIUMINT": funcapi.FieldTypeInteger,
	"FLOAT":     funcapi.FieldTypeFloat,
	"DOUBLE":    funcapi.FieldTypeFloat,
	"DECIMAL":   funcapi.FieldTypeFloat,
	"VARCHAR":   funcapi.FieldTypeString,
	"CHAR":      funcapi.FieldTypeString,
	"TEXT":      funcapi.FieldTypeString,
	"DATETIME":  funcapi.FieldTypeTimestamp,
	"TIMESTAMP": funcapi.FieldTypeTimestamp,
	"DATE":      funcapi.FieldTypeTimestamp,
	"TIME":      funcapi.FieldTypeDuration,

	// PostgreSQL (pgx) - lowercase
	"int2":        funcapi.FieldTypeInteger,
	"int4":        funcapi.FieldTypeInteger,
	"int8":        funcapi.FieldTypeInteger,
	"smallint":    funcapi.FieldTypeInteger,
	"integer":     funcapi.FieldTypeInteger,
	"bigint":      funcapi.FieldTypeInteger,
	"float4":      funcapi.FieldTypeFloat,
	"float8":      funcapi.FieldTypeFloat,
	"numeric":     funcapi.FieldTypeFloat,
	"decimal":     funcapi.FieldTypeFloat,
	"varchar":     funcapi.FieldTypeString,
	"char":        funcapi.FieldTypeString,
	"text":        funcapi.FieldTypeString,
	"bpchar":      funcapi.FieldTypeString,
	"timestamp":   funcapi.FieldTypeTimestamp,
	"timestamptz": funcapi.FieldTypeTimestamp,
	"date":        funcapi.FieldTypeTimestamp,
	"bool":        funcapi.FieldTypeBoolean,
	"boolean":     funcapi.FieldTypeBoolean,
	"interval":    funcapi.FieldTypeDuration,

	// SQL Server
	"NVARCHAR":  funcapi.FieldTypeString,
	"NCHAR":     funcapi.FieldTypeString,
	"DATETIME2": funcapi.FieldTypeTimestamp,
	"BIT":       funcapi.FieldTypeBoolean,
	"REAL":      funcapi.FieldTypeFloat,

	// Oracle
	"VARCHAR2":      funcapi.FieldTypeString,
	"NVARCHAR2":     funcapi.FieldTypeString,
	"CLOB":          funcapi.FieldTypeString,
	"NUMBER":        funcapi.FieldTypeFloat, // Could be int, safer as float
	"BINARY_FLOAT":  funcapi.FieldTypeFloat,
	"BINARY_DOUBLE": funcapi.FieldTypeFloat,
}

func inferType(dbTypeName string) funcapi.FieldType {
	if t, ok := typeMapping[dbTypeName]; ok {
		return t
	}
	if t, ok := typeMapping[strings.ToUpper(dbTypeName)]; ok {
		return t
	}
	if t, ok := typeMapping[strings.ToLower(dbTypeName)]; ok {
		return t
	}
	return funcapi.FieldTypeString
}

func parseFieldType(s string) funcapi.FieldType {
	switch strings.ToLower(s) {
	case "integer":
		return funcapi.FieldTypeInteger
	case "float":
		return funcapi.FieldTypeFloat
	case "boolean":
		return funcapi.FieldTypeBoolean
	case "duration":
		return funcapi.FieldTypeDuration
	case "timestamp":
		return funcapi.FieldTypeTimestamp
	default:
		return funcapi.FieldTypeString
	}
}

func deriveTransform(fieldType funcapi.FieldType) funcapi.FieldTransform {
	switch fieldType {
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

func deriveFilterSummary(fieldType funcapi.FieldType) (funcapi.FieldFilter, funcapi.FieldSummary) {
	switch fieldType {
	case funcapi.FieldTypeInteger, funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		return funcapi.FieldFilterRange, funcapi.FieldSummarySum
	case funcapi.FieldTypeTimestamp:
		return funcapi.FieldFilterRange, funcapi.FieldSummaryMax
	case funcapi.FieldTypeBoolean:
		return funcapi.FieldFilterMultiselect, funcapi.FieldSummaryCount
	default:
		return funcapi.FieldFilterMultiselect, funcapi.FieldSummaryCount
	}
}

// buildColumnMetadata constructs column definitions from SQL query results.
//
// This uses funcapi.Column directly instead of funcapi.ColumnMeta because:
// - Columns are discovered dynamically at runtime from query results
// - There are no static, pre-defined columns to embed ColumnMeta into
// - ColumnMeta is designed for collectors with static columns and custom Value extractors
func (f *funcTable) buildColumnMetadata(
	colTypes []*sql.ColumnType,
	overrides map[string]ColumnConfig,
	defaultSort string,
	sortDesc bool,
) map[string]any {
	columns := make(map[string]any, len(colTypes))

	for i, ct := range colTypes {
		colName := ct.Name()

		fieldType := inferType(ct.DatabaseTypeName())

		override, hasOverride := overrides[colName]
		if hasOverride && override.Type != "" {
			fieldType = parseFieldType(override.Type)
		}

		transform := deriveTransform(fieldType)
		filter, summary := deriveFilterSummary(fieldType)

		visible := true
		if hasOverride && override.Visible != nil {
			visible = *override.Visible
		}

		sortable := true
		if hasOverride && override.Sortable != nil {
			sortable = *override.Sortable
		}

		sort := funcapi.FieldSortAscending
		if colName == defaultSort && sortDesc {
			sort = funcapi.FieldSortDescending
		}

		units := ""
		if hasOverride {
			units = override.Units
		}

		tooltip := colName
		if hasOverride && override.Tooltip != "" {
			tooltip = override.Tooltip
		}

		col := funcapi.Column{
			Index:    i,
			Name:     tooltip,
			Type:     fieldType,
			Units:    units,
			Visible:  visible,
			Sortable: sortable,
			Sort:     sort,
			Filter:   filter,
			Summary:  summary,
			ValueOptions: funcapi.ValueOptions{
				Transform: transform,
			},
		}
		columns[colName] = col.BuildColumn()
	}

	return columns
}
