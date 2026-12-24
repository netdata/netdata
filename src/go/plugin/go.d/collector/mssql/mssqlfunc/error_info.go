// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	mssqlErrorAttrEnabled      = "enabled"
	mssqlErrorAttrNotEnabled   = "not_enabled"
	mssqlErrorAttrNotSupported = "not_supported"
	mssqlErrorAttrNoData       = "no_data"
)

const (
	mssqlErrorSourceConfigured   = "configured-session"
	mssqlErrorSourceSystemHealth = "system-health"

	errorInfoHelpConfigured   = "Recent SQL errors from the configured Extended Events error_reported session."
	errorInfoHelpSystemHealth = "Recent selected SQL errors from the built-in system_health Extended Events session. This fallback does not capture every error_reported event."
)

const errorInfoMethodID = "error-info"

type mssqlErrorRow struct {
	Time        time.Time
	ErrorNumber *int64
	ErrorState  *int64
	Message     string
	Query       string
	QueryHash   string
	Source      string
}

// errorInfoColumn defines a column for the error-info function.
type errorInfoColumn struct {
	funcapi.ColumnMeta
	Value func(*mssqlErrorRow) any
}

func errorInfoColumnSet(cols []errorInfoColumn) funcapi.ColumnSet[errorInfoColumn] {
	return funcapi.Columns(cols, func(c errorInfoColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

var errorInfoColumns = []errorInfoColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "timestamp",
			Tooltip:   "When the error occurred",
			Type:      funcapi.FieldTypeTimestamp,
			Sortable:  true,
			Visible:   true,
			Transform: funcapi.FieldTransformDatetime,
		},
		Value: func(r *mssqlErrorRow) any { return r.Time },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "errorNumber",
			Tooltip:   "SQL Server error number",
			Type:      funcapi.FieldTypeInteger,
			Sortable:  true,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
		},
		Value: func(r *mssqlErrorRow) any {
			if r.ErrorNumber == nil {
				return nil
			}
			return *r.ErrorNumber
		},
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "errorState",
			Tooltip:   "Diagnostic code indicating where the error was raised (1-255)",
			Type:      funcapi.FieldTypeInteger,
			Sortable:  true,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
		},
		Value: func(r *mssqlErrorRow) any {
			if r.ErrorState == nil {
				return nil
			}
			return *r.ErrorState
		},
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "errorMessage",
			Tooltip:   "The error message text",
			Type:      funcapi.FieldTypeString,
			Sortable:  false,
			FullWidth: true,
			Visible:   true,
		},
		Value: func(r *mssqlErrorRow) any { return r.Message },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "query",
			Tooltip:   "The SQL statement that caused the error",
			Type:      funcapi.FieldTypeString,
			Sortable:  false,
			FullWidth: true,
			Visible:   true,
			Transform: funcapi.FieldTransformSQL,
		},
		Value: func(r *mssqlErrorRow) any { return r.Query },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     "queryHash",
			Tooltip:  "Hash of the query for grouping similar statements",
			Type:     funcapi.FieldTypeString,
			Sortable: true,
			Visible:  false,
		},
		Value: func(r *mssqlErrorRow) any { return r.QueryHash },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     "source",
			Tooltip:  "Extended Events source that produced the row",
			Type:     funcapi.FieldTypeString,
			Sortable: true,
			Visible:  true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		Value: func(r *mssqlErrorRow) any { return r.Source },
	},
}

func errorInfoFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             errorInfoMethodID,
		Name:           "Error Info",
		UpdateEvery:    10,
		Help:           "Recent SQL errors from the configured Extended Events session, with system_health fallback when unavailable.",
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{},
	}
}

// funcErrorInfo handles the error-info function.
type funcErrorInfo struct {
	router *router
}

func newFuncErrorInfo(r *router) *funcErrorInfo {
	return &funcErrorInfo{
		router: r,
	}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcErrorInfo)(nil)

func (f *funcErrorInfo) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.ErrorInfo.Disabled {
		return nil, fmt.Errorf("error-info function disabled in configuration")
	}
	return []funcapi.ParamConfig{}, nil
}

func (f *funcErrorInfo) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	r := f.router
	return r.runFunction(ctx, r.deps.DB(), r.cfg.errorInfoTimeout(), f.collectData)
}

func (f *funcErrorInfo) Cleanup(ctx context.Context) {}

func (f *funcErrorInfo) collectData(ctx context.Context) *funcapi.FunctionResponse {
	if f.router.cfg.ErrorInfo.Disabled {
		return funcapi.UnavailableResponse("error-info function has been disabled in configuration")
	}

	sessionName := f.router.cfg.errorInfoSessionName()
	limit := f.router.cfg.topQueriesLimit()
	status, source, rows, err := f.router.fetchMSSQLErrorRows(ctx, sessionName, limit)
	if err != nil {
		if response := f.router.cfg.errorInfoTimeout().contextError(ctx, err); response != nil {
			return response
		}
		if isPermissionError(err) {
			return &funcapi.FunctionResponse{
				Status:  403,
				Message: f.router.errorInfoPermissionMessage(),
			}
		}
		if status == mssqlErrorAttrNotEnabled {
			targetName := "event_file"
			if f.router.cfg.ErrorInfo.UseRingBuffer {
				targetName = "ring_buffer"
			}
			return &funcapi.FunctionResponse{
				Status:  503,
				Message: fmt.Sprintf("error-info not enabled: Extended Events session not found or %s target missing", targetName),
			}
		}
		return &funcapi.FunctionResponse{
			Status:  500,
			Message: fmt.Sprintf("error-info query failed: %v", err),
		}
	}

	data := make([][]any, 0, len(rows))
	for i := range rows {
		row := make([]any, len(errorInfoColumns))
		for j, col := range errorInfoColumns {
			row[j] = col.Value(&rows[i])
		}
		data = append(data, row)
	}

	cs := errorInfoColumnSet(errorInfoColumns)

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              errorInfoHelp(source),
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: "timestamp",
	}
}

func errorInfoHelp(source string) string {
	if source == mssqlErrorSourceSystemHealth {
		return errorInfoHelpSystemHealth
	}
	return errorInfoHelpConfigured
}

func (r *router) errorInfoPermissionMessage() string {
	permission := r.serverStatePermission()
	if r.deps.ServerInfo().AzureSQLDatabase && r.cfg.ErrorInfo.UseRingBuffer {
		permission = "VIEW DATABASE STATE"
	}
	return fmt.Sprintf("error-info requires %s permission. Grant with: GRANT %s TO [netdata_user];", permission, permission)
}

func rowString(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	case []byte:
		return string(v)
	default:
		return fmt.Sprint(v)
	}
}

func (r *router) fetchMSSQLErrorRows(ctx context.Context, sessionName string, limit int) (string, string, []mssqlErrorRow, error) {
	if limit <= 0 {
		limit = 500
	}

	target, available, err := r.resolveMSSQLXEventReadTarget(ctx, sessionName, r.cfg.ErrorInfo.UseRingBuffer)
	if err != nil {
		return mssqlErrorAttrNotEnabled, "", nil, err
	}
	if !available {
		if r.deps.ServerInfo().AzureSQLDatabase {
			return mssqlErrorAttrNotEnabled, "", nil, errors.New("session not found")
		}
		return r.fetchMSSQLErrorRowsFromSystemHealth(ctx, limit)
	}
	status, source, rows, err := r.fetchMSSQLErrorRowsFromTarget(ctx, target, sessionName, limit, mssqlErrorSourceConfigured)
	if err == nil || r.deps.ServerInfo().AzureSQLDatabase || !shouldFallbackErrorInfo(err) {
		return status, source, rows, err
	}
	return r.fetchMSSQLErrorRowsFromSystemHealth(ctx, limit)
}

func (r *router) fetchMSSQLErrorRowsFromSystemHealth(ctx context.Context, limit int) (string, string, []mssqlErrorRow, error) {
	if !r.cfg.ErrorInfo.UseRingBuffer {
		target, available, err := r.resolveMSSQLXEventReadTarget(ctx, "system_health", false)
		if err != nil && !shouldFallbackErrorInfo(err) {
			return mssqlErrorAttrNotSupported, mssqlErrorSourceSystemHealth, nil, err
		}
		if err == nil && available {
			status, source, rows, err := r.fetchMSSQLErrorRowsFromTarget(ctx, target, "system_health", limit, mssqlErrorSourceSystemHealth)
			if err == nil || !shouldFallbackErrorInfo(err) {
				return status, source, rows, err
			}
		}
	}

	target, available, err := r.resolveMSSQLXEventReadTarget(ctx, "system_health", true)
	if err != nil {
		return mssqlErrorAttrNotSupported, mssqlErrorSourceSystemHealth, nil, err
	}
	if !available {
		return mssqlErrorAttrNotEnabled, mssqlErrorSourceSystemHealth, nil, errors.New("system_health ring_buffer target unavailable")
	}
	return r.fetchMSSQLErrorRowsFromTarget(ctx, target, "system_health", limit, mssqlErrorSourceSystemHealth)
}

func shouldFallbackErrorInfo(err error) bool {
	return !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!isPermissionError(err)
}

func (r *router) fetchMSSQLErrorRowsFromTarget(ctx context.Context, target mssqlXEventReadTarget, sessionName string, limit int, source string) (string, string, []mssqlErrorRow, error) {
	var query string
	var args []any
	if target.filePath != "" {
		query = queryMSSQLErrorInfoEventFile
		args = append(target.fileQueryArgs("error_reported"), sql.Named("limit", limit))
	} else {
		query = queryMSSQLErrorInfoRingBuffer
		if r.deps.ServerInfo().AzureSQLDatabase {
			query = queryMSSQLErrorInfoDatabaseRingBuffer
		}
		args = []any{sql.Named("sessionName", sessionName), sql.Named("limit", limit)}
	}

	rows, err := r.deps.DB().QueryContext(ctx, query, args...)
	if err != nil {
		return mssqlErrorAttrNotSupported, source, nil, err
	}
	defer rows.Close()

	var results []mssqlErrorRow
	for rows.Next() {
		var (
			ts          sql.NullTime
			errNo       sql.NullInt64
			errState    sql.NullInt64
			message     sql.NullString
			sqlText     sql.NullString
			queryHash   sql.NullString
			errNoPtr    *int64
			errStatePtr *int64
		)
		if err := rows.Scan(&ts, &errNo, &errState, &message, &sqlText, &queryHash); err != nil {
			return mssqlErrorAttrNotSupported, source, nil, err
		}
		if errNo.Valid {
			val := errNo.Int64
			errNoPtr = &val
		}
		if errState.Valid {
			val := errState.Int64
			errStatePtr = &val
		}
		results = append(results, mssqlErrorRow{
			Time:        ts.Time,
			ErrorNumber: errNoPtr,
			ErrorState:  errStatePtr,
			Message:     message.String,
			Query:       sqlText.String,
			QueryHash:   mssqlQueryHashToHex(queryHash.String),
			Source:      source,
		})
	}
	if err := rows.Err(); err != nil {
		return mssqlErrorAttrNotSupported, source, nil, err
	}

	return mssqlErrorAttrEnabled, source, results, nil
}

// mssqlQueryHashToHex converts the unsigned-64-bit decimal rendering that Extended Events
// uses for query_hash into the 0x-prefixed form Query Store comparisons use, so that a
// row of Error Info can be matched with a query. Returns "" when the value is not a uint64.
func mssqlQueryHashToHex(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		return s
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("0x%016X", v)
}
