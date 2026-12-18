// SPDX-License-Identifier: GPL-3.0-or-later

package proxysqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const proxysqlMaxQueryTextLength = 4096

const (
	topQueriesMethodID = "top-queries"
	paramSort          = "__sort"
)

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           "Top SQL queries from ProxySQL query digest stats",
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(proxysqlAllColumns)},
	}}
}

// proxysqlColumn defines metadata for a ProxySQL query digest column.
// Embeds funcapi.ColumnMeta for UI rendering and adds ProxySQL-specific fields.
type proxysqlColumn struct {
	funcapi.ColumnMeta

	// DBColumn is the database column name
	DBColumn string
	// IsMicroseconds indicates if the value is in microseconds (needs /1000 conversion)
	IsMicroseconds bool
	// sortOpt indicates whether this column appears in the sort dropdown
	sortOpt bool
	// sortLbl is the label shown in the sort dropdown
	sortLbl string
	// defaultSort indicates whether this is the default sort column
	defaultSort bool
}

// funcapi.SortableColumn interface implementation for proxysqlColumn.
func (c proxysqlColumn) IsSortOption() bool  { return c.sortOpt }
func (c proxysqlColumn) SortLabel() string   { return c.sortLbl }
func (c proxysqlColumn) IsDefaultSort() bool { return c.defaultSort }
func (c proxysqlColumn) ColumnName() string  { return c.Name }
func (c proxysqlColumn) SortColumn() string  { return "" }

// proxysqlColumnSet creates a ColumnSet from a slice of proxysqlColumn.
func proxysqlColumnSet(cols []proxysqlColumn) funcapi.ColumnSet[proxysqlColumn] {
	return funcapi.Columns(cols, func(c proxysqlColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

var proxysqlAllColumns = []proxysqlColumn{
	{ColumnMeta: funcapi.ColumnMeta{Name: "digest", Tooltip: "Digest", Type: funcapi.FieldTypeString, Visible: false, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, UniqueKey: true, Sortable: true}, DBColumn: "digest"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Visible: true, Transform: funcapi.FieldTransformSQL, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sticky: true, FullWidth: true, Sortable: true}, DBColumn: "digest_text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "schema", Tooltip: "Schema", Type: funcapi.FieldTypeString, Visible: true, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, GroupBy: &funcapi.GroupByOptions{IsDefault: true}, Sortable: true}, DBColumn: "schemaname"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "user", Tooltip: "User", Type: funcapi.FieldTypeString, Visible: false, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, GroupBy: &funcapi.GroupByOptions{}, Sortable: true}, DBColumn: "username"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "hostgroup", Tooltip: "Hostgroup", Type: funcapi.FieldTypeInteger, Visible: false, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterRange, GroupBy: &funcapi.GroupByOptions{}, Sortable: true}, DBColumn: "hostgroup"},

	{ColumnMeta: funcapi.ColumnMeta{Name: "calls", Tooltip: "Calls", Type: funcapi.FieldTypeInteger, Visible: true, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Calls", Title: "Number of Calls", IsDefault: true}, Sortable: true}, DBColumn: "count_star", sortOpt: true, sortLbl: "Top queries by Number of Calls"},

	{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Tooltip: "Total Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Visible: true, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Time", Title: "Execution Time", IsDefault: true}, Sortable: true}, DBColumn: "sum_time", IsMicroseconds: true, sortOpt: true, sortLbl: "Top queries by Total Execution Time", defaultSort: true},
	{ColumnMeta: funcapi.ColumnMeta{Name: "avgTime", Tooltip: "Avg Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Visible: true, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMean, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Time", Title: "Execution Time"}, Sortable: true}, DBColumn: "avg_time", IsMicroseconds: true, sortOpt: true, sortLbl: "Top queries by Average Execution Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "minTime", Tooltip: "Min Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Visible: false, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMin, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Time", Title: "Execution Time"}, Sortable: true}, DBColumn: "min_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{Name: "maxTime", Tooltip: "Max Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Visible: false, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMax, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Time", Title: "Execution Time"}, Sortable: true}, DBColumn: "max_time", IsMicroseconds: true},

	{ColumnMeta: funcapi.ColumnMeta{Name: "rowsAffected", Tooltip: "Rows Affected", Type: funcapi.FieldTypeInteger, Visible: true, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Rows", Title: "Rows"}, Sortable: true}, DBColumn: "sum_rows_affected", sortOpt: true, sortLbl: "Top queries by Rows Affected"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "rowsSent", Tooltip: "Rows Sent", Type: funcapi.FieldTypeInteger, Visible: true, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Rows", Title: "Rows"}, Sortable: true}, DBColumn: "sum_rows_sent", sortOpt: true, sortLbl: "Top queries by Rows Sent"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "errors", Tooltip: "Errors", Type: funcapi.FieldTypeInteger, Visible: true, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Errors", Title: "Errors & Warnings"}, Sortable: true}, DBColumn: "sum_errors", sortOpt: true, sortLbl: "Top queries by Errors"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "warnings", Tooltip: "Warnings", Type: funcapi.FieldTypeInteger, Visible: true, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Filter: funcapi.FieldFilterRange, Chart: &funcapi.ChartOptions{Group: "Errors", Title: "Errors & Warnings"}, Sortable: true}, DBColumn: "sum_warnings", sortOpt: true, sortLbl: "Top queries by Warnings"},

	{ColumnMeta: funcapi.ColumnMeta{Name: "firstSeen", Tooltip: "First Seen", Type: funcapi.FieldTypeString, Visible: false, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sortable: true}, DBColumn: "first_seen"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "lastSeen", Tooltip: "Last Seen", Type: funcapi.FieldTypeString, Visible: false, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sortable: true}, DBColumn: "last_seen"},
}

type Deps interface {
	DB() (*sql.DB, error)
}

type Config struct {
	Disabled bool
	Limit    int
	Timeout  time.Duration
}

type handler struct {
	deps Deps
	cfg  Config

	mu      sync.Mutex
	columns map[string]bool
}

func New(deps Deps, cfg Config) funcapi.MethodHandler {
	return &handler{deps: deps, cfg: cfg}
}

func (h *handler) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if method != topQueriesMethodID {
		return nil, fmt.Errorf("unknown method: %s", method)
	}
	if h.cfg.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	db, err := h.deps.DB()
	if err != nil {
		return nil, err
	}
	cols, err := h.availableColumns(ctx, db)
	if err != nil {
		return nil, err
	}
	return []funcapi.ParamConfig{funcapi.BuildSortParam(cols)}, nil
}

func (h *handler) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != topQueriesMethodID {
		return funcapi.NotFoundResponse(method)
	}
	if h.cfg.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	db, err := h.deps.DB()
	if err != nil {
		return funcapi.UnavailableResponse(fmt.Sprintf("failed to open connection: %v", err))
	}
	ctx, cancel := context.WithTimeout(ctx, h.cfg.Timeout)
	defer cancel()
	return h.collectTopQueries(ctx, db, params.Column(paramSort))
}

func (h *handler) Cleanup(context.Context) {}

func (h *handler) detectColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.columns != nil {
		return h.columns, nil
	}

	rows, err := db.QueryContext(ctx, "SELECT * FROM stats_mysql_query_digest WHERE 1=0")
	if err != nil {
		return nil, fmt.Errorf("failed to query stats_mysql_query_digest columns: %w", err)
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to read columns: %w", err)
	}

	cols := make(map[string]bool, len(names))
	for _, name := range names {
		cols[strings.ToLower(name)] = true
	}
	h.columns = cols
	return cols, nil
}

func (h *handler) availableColumns(ctx context.Context, db *sql.DB) ([]proxysqlColumn, error) {
	available, err := h.detectColumns(ctx, db)
	if err != nil {
		return nil, err
	}
	var cols []proxysqlColumn
	for _, col := range proxysqlAllColumns {
		if col.DBColumn == "" || available[strings.ToLower(col.DBColumn)] {
			cols = append(cols, col)
		}
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("no columns available in stats_mysql_query_digest")
	}
	return cols, nil
}

func mapAndValidateProxySQLSortColumn(input string, cs funcapi.ColumnSet[proxysqlColumn]) string {
	if cs.ContainsColumn(input) {
		return input
	}
	if cs.ContainsColumn("totalTime") {
		return "totalTime"
	}
	if cs.ContainsColumn("calls") {
		return "calls"
	}
	names := cs.Names()
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

func buildProxySQLDynamicSQL(cols []proxysqlColumn, sortColumn string, limit int) string {
	selectParts := make([]string, 0, len(cols))
	for _, col := range cols {
		expr := col.DBColumn
		if col.IsMicroseconds {
			expr = fmt.Sprintf("%s/1000", col.DBColumn)
		}
		selectParts = append(selectParts, fmt.Sprintf("%s AS `%s`", expr, col.Name))
	}

	return fmt.Sprintf(`
SELECT %s
FROM stats_mysql_query_digest
ORDER BY `+"`%s`"+` DESC
LIMIT %d
`, strings.Join(selectParts, ", "), sortColumn, limit)
}

func scanProxySQLDynamicRows(rows *sql.Rows, cols []proxysqlColumn) ([][]any, error) {
	data := make([][]any, 0, 500)

	valuePtrs := make([]any, len(cols))
	values := make([]any, len(cols))

	for rows.Next() {
		for i, col := range cols {
			switch col.Type {
			case funcapi.FieldTypeString:
				var v sql.NullString
				values[i] = &v
			case funcapi.FieldTypeInteger:
				var v sql.NullInt64
				values[i] = &v
			case funcapi.FieldTypeDuration:
				var v sql.NullFloat64
				values[i] = &v
			default:
				var v any
				values[i] = &v
			}
			valuePtrs[i] = values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("row scan failed: %w", err)
		}

		row := make([]any, len(cols))
		for i, col := range cols {
			switch v := values[i].(type) {
			case *sql.NullString:
				if v.Valid {
					s := v.String
					if col.Name == "query" {
						s = strmutil.TruncateText(s, proxysqlMaxQueryTextLength)
					}
					row[i] = s
				} else {
					row[i] = ""
				}
			case *sql.NullInt64:
				if v.Valid {
					row[i] = v.Int64
				} else {
					row[i] = int64(0)
				}
			case *sql.NullFloat64:
				if v.Valid {
					row[i] = v.Float64
				} else {
					row[i] = float64(0)
				}
			default:
				row[i] = nil
			}
		}
		data = append(data, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration error: %w", err)
	}

	return data, nil
}

func (h *handler) collectTopQueries(ctx context.Context, db *sql.DB, sortColumn string) *funcapi.FunctionResponse {
	cols, err := h.availableColumns(ctx, db)
	if err != nil {
		return &funcapi.FunctionResponse{Status: 500, Message: fmt.Sprintf("failed to detect available columns: %v", err)}
	}
	cs := proxysqlColumnSet(cols)
	sortColumn = mapAndValidateProxySQLSortColumn(sortColumn, cs)

	limit := h.cfg.Limit

	query := buildProxySQLDynamicSQL(cols, sortColumn, limit)
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return &funcapi.FunctionResponse{Status: 504, Message: "query timed out"}
		}
		return &funcapi.FunctionResponse{Status: 500, Message: fmt.Sprintf("query failed: %v", err)}
	}
	defer rows.Close()

	data, err := scanProxySQLDynamicRows(rows, cols)
	if err != nil {
		return &funcapi.FunctionResponse{Status: 500, Message: err.Error()}
	}

	defaultSort := "totalTime"
	if !cs.ContainsColumn(defaultSort) {
		defaultSort = "calls"
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              "Top SQL queries from ProxySQL stats_mysql_query_digest",
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: defaultSort,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
		ChartingConfig:    cs.BuildCharting(),
	}
}
