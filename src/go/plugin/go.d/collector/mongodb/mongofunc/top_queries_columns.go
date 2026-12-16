// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	topQueriesDefaultSort   = "execution_time"
	topQueriesMaxTextLength = 4096
)

// topQueriesColumn is a table column filled from one field of a profiled operation.
type topQueriesColumn struct {
	funcapi.ColumnMeta

	field string // in system.profile
	value func(*profiledOperation) any
	// sortKey orders the operations when the column is the selected sort option. Columns without it are no option.
	sortKey func(*profiledOperation) int64
}

// funcapi.SortableColumn interface implementation for topQueriesColumn.
func (c topQueriesColumn) IsSortOption() bool  { return c.sortKey != nil }
func (c topQueriesColumn) SortLabel() string   { return "Top queries by " + c.Tooltip }
func (c topQueriesColumn) IsDefaultSort() bool { return c.Name == topQueriesDefaultSort }
func (c topQueriesColumn) ColumnName() string  { return c.Name }
func (c topQueriesColumn) SortColumn() string  { return c.field }

func topQueriesColumnSet(columns []topQueriesColumn) funcapi.ColumnSet[topQueriesColumn] {
	return funcapi.Columns(columns, func(c topQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// topQueriesColumnsOf returns the columns that at least one of the operations fills. Which fields an operation has
// depends on its type and on the server version.
func topQueriesColumnsOf(operations []profiledOperation) []topQueriesColumn {
	// The profiler writes these for every operation. They remain when there are no operations.
	fields := map[string]bool{"ts": true, "op": true, "ns": true, "command": true, "millis": true}
	for _, operation := range operations {
		maps.Copy(fields, operation.fields)
	}
	return slices.DeleteFunc(slices.Clone(topQueriesColumns), func(c topQueriesColumn) bool {
		return !fields[c.field]
	})
}

// topQueriesSortColumn returns the sort option of a system.profile field, or the default one.
func topQueriesSortColumn(field string) topQueriesColumn {
	var defaultColumn topQueriesColumn
	for _, column := range topQueriesColumns {
		if column.IsSortOption() && column.field == field {
			return column
		}
		if column.IsDefaultSort() {
			defaultColumn = column
		}
	}
	return defaultColumn
}

// topQueriesColumns are all the columns, in display order.
var topQueriesColumns = []topQueriesColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "timestamp",
			Tooltip:       "Timestamp",
			Type:          funcapi.FieldTypeTimestamp,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualValue,
			Summary:       funcapi.FieldSummaryMax,
			Transform:     funcapi.FieldTransformDatetime,
			UniqueKey:     true,
		},
		field:   "ts",
		value:   func(o *profiledOperation) any { return o.Timestamp.Format(time.RFC3339Nano) },
		sortKey: func(o *profiledOperation) int64 { return o.Timestamp.UnixMilli() },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "namespace",
			Tooltip:       "Namespace",
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			Sticky:        true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
			ExpandFilter:  true,
			GroupBy: &funcapi.GroupByOptions{
				IsDefault: true,
			},
		},
		field: "ns",
		value: func(o *profiledOperation) any { return o.Namespace },
	},
	textColumn("operation", "Operation", "op", func(o *profiledOperation) string { return o.Op }).groupable(),
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "query",
			Tooltip:       "Query",
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			FullWidth:     true,
			Wrap:          true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
		},
		field: "command",
		value: func(o *profiledOperation) any { return queryText(o) },
	},
	durationColumn("execution_time", "Execution Time", "millis", time.Millisecond,
		func(o *profiledOperation) *int64 { return &o.Millis }).defaultChart(),
	docsColumn("docs_examined", "Docs Examined", "docsExamined",
		func(o *profiledOperation) int64 { return o.DocsExamined }),
	docsColumn("keys_examined", "Keys Examined", "keysExamined",
		func(o *profiledOperation) int64 { return o.KeysExamined }),
	docsColumn("docs_returned", "Docs Returned", "nreturned",
		func(o *profiledOperation) int64 { return o.DocsReturned }),
	textColumn("plan_summary", "Plan Summary", "planSummary",
		func(o *profiledOperation) string { return o.PlanSummary }),

	textColumn("client", "Client", "client", func(o *profiledOperation) string { return o.Client }).groupable(),
	textColumn("user", "User", "user", func(o *profiledOperation) string { return o.User }).groupable(),
	docsColumn("docs_deleted", "Docs Deleted", "ndeleted",
		func(o *profiledOperation) int64 { return o.DocsDeleted }).hidden(),
	docsColumn("docs_inserted", "Docs Inserted", "ninserted",
		func(o *profiledOperation) int64 { return o.DocsInserted }).hidden(),
	docsColumn("docs_modified", "Docs Modified", "nModified",
		func(o *profiledOperation) int64 { return o.DocsModified }).hidden(),
	countColumn("response_length", "Response Length", "responseLength", funcapi.ChartOptions{
		Group: "Response",
		Title: "Response Size",
	}, func(o *profiledOperation) int64 { return o.ResponseLength }).hidden(),
	countColumn("num_yield", "Num Yield", "numYield", funcapi.ChartOptions{
		Group: "Yield",
		Title: "Yield",
	}, func(o *profiledOperation) int64 { return o.NumYield }).hidden(),
	textColumn("app_name", "App Name", "appName", func(o *profiledOperation) string { return o.AppName }).groupable(),
	flagColumn("cursor_exhausted", "Cursor Exhausted", "cursorExhausted",
		func(o *profiledOperation) *bool { return o.CursorExhausted }),
	flagColumn("has_sort_stage", "Has Sort Stage", "hasSortStage",
		func(o *profiledOperation) *bool { return o.HasSortStage }),
	flagColumn("uses_disk", "Uses Disk", "usedDisk", func(o *profiledOperation) *bool { return o.UsedDisk }),
	flagColumn("from_multi_planner", "From Multi Planner", "fromMultiPlanner",
		func(o *profiledOperation) *bool { return o.FromMultiPlanner }),
	flagColumn("replanned", "Replanned", "replanned", func(o *profiledOperation) *bool { return o.Replanned }),

	textColumn("query_hash", "Query Hash", "queryHash",
		func(o *profiledOperation) string { return o.QueryHash }).hidden(),
	textColumn("plan_cache_key", "Plan Cache Key", "planCacheKey",
		func(o *profiledOperation) string { return o.PlanCacheKey }).hidden(),
	durationColumn("planning_time", "Planning Time", "planningTimeMicros", time.Microsecond,
		func(o *profiledOperation) *int64 { return o.PlanningTimeMicros }).hidden(),
	durationColumn("cpu_time", "CPU Time", "cpuNanos", time.Nanosecond,
		func(o *profiledOperation) *int64 { return o.CPUNanos }).hidden(),
	textColumn("query_framework", "Query Framework", "queryFramework",
		func(o *profiledOperation) string { return o.QueryFramework }).hidden(),
	textColumn("query_shape_hash", "Query Shape Hash", "queryShapeHash",
		func(o *profiledOperation) string { return o.QueryShapeHash }).hidden(),
}

func (c topQueriesColumn) hidden() topQueriesColumn {
	c.Visible = false
	return c
}

func (c topQueriesColumn) groupable() topQueriesColumn {
	c.GroupBy = &funcapi.GroupByOptions{}
	return c
}

func (c topQueriesColumn) defaultChart() topQueriesColumn {
	c.Chart.IsDefault = true
	return c
}

func textColumn(name, tooltip, field string, text func(*profiledOperation) string) topQueriesColumn {
	return topQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          name,
			Tooltip:       tooltip,
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
		},
		field: field,
		value: func(o *profiledOperation) any { return text(o) },
	}
}

// flagColumn shows Yes or No, or nothing when the operation does not have the flag.
func flagColumn(name, tooltip, field string, flag func(*profiledOperation) *bool) topQueriesColumn {
	column := textColumn(name, tooltip, field, nil).hidden()
	column.value = func(o *profiledOperation) any {
		v := flag(o)
		switch {
		case v == nil:
			return nil
		case *v:
			return "Yes"
		default:
			return "No"
		}
	}
	return column
}

func docsColumn(name, tooltip, field string, count func(*profiledOperation) int64) topQueriesColumn {
	return countColumn(name, tooltip, field, funcapi.ChartOptions{
		Group: "Docs",
		Title: "Documents",
	}, count)
}

func countColumn(
	name, tooltip, field string,
	chart funcapi.ChartOptions,
	count func(*profiledOperation) int64,
) topQueriesColumn {
	return topQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          name,
			Tooltip:       tooltip,
			Type:          funcapi.FieldTypeInteger,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualValue,
			Summary:       funcapi.FieldSummarySum,
			Transform:     funcapi.FieldTransformNumber,
			Chart:         &chart,
		},
		field:   field,
		value:   func(o *profiledOperation) any { return count(o) },
		sortKey: count,
	}
}

// durationColumn shows seconds, or nothing when the server did not measure the duration.
func durationColumn(
	name, tooltip, field string,
	unit time.Duration,
	duration func(*profiledOperation) *int64,
) topQueriesColumn {
	return topQueriesColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          name,
			Tooltip:       tooltip,
			Type:          funcapi.FieldTypeDuration,
			Units:         "seconds",
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Summary:       funcapi.FieldSummarySum,
			Transform:     funcapi.FieldTransformDuration,
			DecimalPoints: 3,
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		field: field,
		value: func(o *profiledOperation) any {
			v := duration(o)
			if v == nil {
				return nil
			}
			return float64(*v) / float64(time.Second/unit)
		},
		sortKey: func(o *profiledOperation) int64 {
			v := duration(o)
			if v == nil {
				return 0
			}
			return *v
		},
	}
}

func queryText(o *profiledOperation) string {
	text, err := json.Marshal(o.Command)
	if err != nil {
		return "{}"
	}
	return strmutil.TruncateText(string(text), topQueriesMaxTextLength)
}
