// SPDX-License-Identifier: GPL-3.0-or-later

package proxysqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const maxQueryTextLength = 4096

// digestColumn is one Top Queries column: how the UI shows it and which stats_mysql_query_digest column feeds it.
type digestColumn struct {
	funcapi.ColumnMeta

	// dbColumn is the stats_mysql_query_digest column that feeds the value.
	dbColumn string
	// expr is the SQL expression of the value when it is not dbColumn as is.
	expr string
	// sortOption offers the column in the sort selector, as sortLabel.
	sortOption bool
	sortLabel  string
	// defaultSort marks the column that sorts the table when the request names no valid column.
	defaultSort bool
}

// funcapi.SortableColumn implementation.
func (c digestColumn) IsSortOption() bool  { return c.sortOption }
func (c digestColumn) SortLabel() string   { return c.sortLabel }
func (c digestColumn) IsDefaultSort() bool { return c.defaultSort }
func (c digestColumn) ColumnName() string  { return c.Name }
func (c digestColumn) SortColumn() string  { return "" }

func newColumnSet(cols []digestColumn) funcapi.ColumnSet[digestColumn] {
	return funcapi.Columns(cols, func(c digestColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// digestColumns are the Top Queries columns. A response uses those whose dbColumn the ProxySQL version has:
// client_address arrived in 2.0.1 and the row counts in 2.0.7.
var digestColumns = []digestColumn{
	// The value joins the table's primary key; availableColumns builds it from the key columns the version has.
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      rowIDColumn,
			Tooltip:   "Row ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			UniqueKey: true,
			Sortable:  true,
		},
		dbColumn: "digest",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "digest",
			Tooltip:   "Digest",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			Sortable:  true,
		},
		dbColumn: "digest",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "query",
			Tooltip:   "Query",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Transform: funcapi.FieldTransformSQL,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			Sticky:    true,
			FullWidth: true,
			Sortable:  true,
		},
		dbColumn: "digest_text",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "schema",
			Tooltip:   "Schema",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			GroupBy: &funcapi.GroupByOptions{
				IsDefault: true,
			},
			Sortable: true,
		},
		dbColumn: "schemaname",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "user",
			Tooltip:   "User",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
			GroupBy:   &funcapi.GroupByOptions{},
			Sortable:  true,
		},
		dbColumn: "username",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "hostgroup",
			Tooltip:   "Hostgroup",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterRange,
			GroupBy:   &funcapi.GroupByOptions{},
			Sortable:  true,
		},
		dbColumn: "hostgroup",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "calls",
			Tooltip:   "Calls",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group:     "Calls",
				Title:     "Number of Calls",
				IsDefault: true,
			},
			Sortable: true,
		},
		dbColumn:   "count_star",
		sortOption: true,
		sortLabel:  "Top queries by Number of Calls",
	},

	// The times are in microseconds. The admin interface is SQLite, where dividing by an integer drops the fraction.
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "totalTime",
			Tooltip:       "Total Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       true,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummarySum,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group:     "Time",
				Title:     "Execution Time",
				IsDefault: true,
			},
			Sortable: true,
		},
		dbColumn:    "sum_time",
		expr:        "sum_time/1000.0",
		sortOption:  true,
		sortLabel:   "Top queries by Total Execution Time",
		defaultSort: true,
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "minTime",
			Tooltip:       "Min Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       false,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMin,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
			Sortable: true,
		},
		dbColumn: "min_time",
		expr:     "min_time/1000.0",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "maxTime",
			Tooltip:       "Max Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			Visible:       false,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
			Sortable: true,
		},
		dbColumn: "max_time",
		expr:     "max_time/1000.0",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rowsAffected",
			Tooltip:   "Rows Affected",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
			Sortable: true,
		},
		dbColumn:   "sum_rows_affected",
		sortOption: true,
		sortLabel:  "Top queries by Rows Affected",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rowsSent",
			Tooltip:   "Rows Sent",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
			Sortable: true,
		},
		dbColumn:   "sum_rows_sent",
		sortOption: true,
		sortLabel:  "Top queries by Rows Sent",
	},

	// Unix seconds, in milliseconds for the datetime transform.
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "firstSeen",
			Tooltip:   "First Seen",
			Type:      funcapi.FieldTypeTimestamp,
			Visible:   false,
			Transform: funcapi.FieldTransformDatetime,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryMin,
			Filter:    funcapi.FieldFilterRange,
			Sortable:  true,
		},
		dbColumn: "first_seen",
		expr:     "first_seen*1000",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "lastSeen",
			Tooltip:   "Last Seen",
			Type:      funcapi.FieldTypeTimestamp,
			Visible:   false,
			Transform: funcapi.FieldTransformDatetime,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMax,
			Filter:    funcapi.FieldFilterRange,
			Sortable:  true,
		},
		dbColumn: "last_seen",
		expr:     "last_seen*1000",
	},
}

func (h *handler) topQueries(ctx context.Context, db *sql.DB, sortColumn string) *funcapi.FunctionResponse {
	cols, err := h.availableColumns(ctx, db)
	if err != nil {
		return queryErrorResponse(ctx, err)
	}
	cs := newColumnSet(cols)

	rows, err := db.QueryContext(ctx, topQueriesSQL(cols, resolveSortColumn(sortColumn, cs), h.cfg.Limit))
	if err != nil {
		return queryErrorResponse(ctx, fmt.Errorf("query stats_mysql_query_digest: %w", err))
	}
	defer func() { _ = rows.Close() }()

	data, err := scanTopQueries(rows, cols)
	if err != nil {
		return queryErrorResponse(ctx, err)
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              topQueriesHelp,
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: resolveSortColumn("", cs),
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
		ChartingConfig:    cs.BuildCharting(),
	}
}

func queryErrorResponse(ctx context.Context, err error) *funcapi.FunctionResponse {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &funcapi.FunctionResponse{
			Status:  504,
			Message: "query timed out",
		}
	}
	return &funcapi.FunctionResponse{
		Status:  500,
		Message: err.Error(),
	}
}

const rowIDColumn = "rowId"

// digestKeyColumns are the primary key of stats_mysql_query_digest. Releases before 2.0.1 have no client_address.
var digestKeyColumns = []string{"hostgroup", "schemaname", "username", "client_address", "digest"}

// availableColumns returns the Top Queries columns that the ProxySQL version has.
func (h *handler) availableColumns(ctx context.Context, db *sql.DB) ([]digestColumn, error) {
	available, err := h.digestTableColumns(ctx, db)
	if err != nil {
		return nil, err
	}
	var cols []digestColumn
	for _, col := range digestColumns {
		if !available[col.dbColumn] {
			continue
		}
		if col.Name == rowIDColumn {
			col.expr = rowIDExpr(available)
		}
		cols = append(cols, col)
	}
	if len(cols) == 0 {
		return nil, errors.New("stats_mysql_query_digest has none of the Top Queries columns")
	}
	return cols, nil
}

// rowIDExpr joins the key columns of the table. Only hostgroup can be NULL.
func rowIDExpr(available map[string]bool) string {
	var parts []string
	for _, name := range digestKeyColumns {
		if !available[name] {
			continue
		}
		if name == "hostgroup" {
			name = "COALESCE(hostgroup, '')"
		}
		parts = append(parts, name)
	}
	return strings.Join(parts, " || '|' || ")
}

// digestTableColumns reads the column names of stats_mysql_query_digest once and caches them for the job.
func (h *handler) digestTableColumns(ctx context.Context, db *sql.DB) (map[string]bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tableColumns != nil {
		return h.tableColumns, nil
	}

	rows, err := db.QueryContext(ctx, "SELECT * FROM stats_mysql_query_digest WHERE 1=0")
	if err != nil {
		return nil, fmt.Errorf("read stats_mysql_query_digest columns: %w", err)
	}
	defer func() { _ = rows.Close() }()

	names, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("read stats_mysql_query_digest columns: %w", err)
	}
	cols := make(map[string]bool, len(names))
	for _, name := range names {
		cols[strings.ToLower(name)] = true
	}
	h.tableColumns = cols
	return cols, nil
}

// resolveSortColumn returns the requested column when the table has it, otherwise the default sort column:
// total time, then calls, then the first column.
func resolveSortColumn(requested string, cs funcapi.ColumnSet[digestColumn]) string {
	for _, name := range []string{requested, "totalTime", "calls"} {
		if name != "" && cs.ContainsColumn(name) {
			return name
		}
	}
	if names := cs.Names(); len(names) > 0 {
		return names[0]
	}
	return ""
}

func topQueriesSQL(cols []digestColumn, sortColumn string, limit int) string {
	selectList := make([]string, 0, len(cols))
	for _, col := range cols {
		expr := col.expr
		if expr == "" {
			expr = col.dbColumn
		}
		selectList = append(selectList, fmt.Sprintf("%s AS `%s`", expr, col.Name))
	}

	return fmt.Sprintf(`
SELECT %s
FROM stats_mysql_query_digest
ORDER BY `+"`%s`"+` DESC
LIMIT %d
`, strings.Join(selectList, ", "), sortColumn, limit)
}

// scanTopQueries converts the rows to table cells. NULL becomes the zero value of the column type.
func scanTopQueries(rows *sql.Rows, cols []digestColumn) ([][]any, error) {
	dest := make([]any, len(cols))
	for i, col := range cols {
		switch col.Type {
		case funcapi.FieldTypeString:
			dest[i] = new(sql.NullString)
		case funcapi.FieldTypeInteger, funcapi.FieldTypeTimestamp:
			dest[i] = new(sql.NullInt64)
		case funcapi.FieldTypeDuration:
			dest[i] = new(sql.NullFloat64)
		default:
			dest[i] = new(any)
		}
	}

	data := [][]any{}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("read a digest row: %w", err)
		}
		row := make([]any, len(cols))
		for i, col := range cols {
			switch v := dest[i].(type) {
			case *sql.NullString:
				row[i] = v.String
				if col.Name == "query" {
					row[i] = strmutil.TruncateText(v.String, maxQueryTextLength)
				}
			case *sql.NullInt64:
				row[i] = v.Int64
			case *sql.NullFloat64:
				row[i] = v.Float64
			}
		}
		data = append(data, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read digest rows: %w", err)
	}
	return data, nil
}
