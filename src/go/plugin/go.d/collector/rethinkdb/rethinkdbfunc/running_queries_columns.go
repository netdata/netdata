// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdbfunc

import (
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

type runningQueriesColumn struct {
	funcapi.ColumnMeta
	value       func(Job) any
	sortOpt     bool   // whether this column appears as a sort option
	sortLbl     string // label for sort option dropdown
	defaultSort bool   // default sort column
}

// funcapi.SortableColumn interface implementation for runningQueriesColumn.
func (c runningQueriesColumn) IsSortOption() bool  { return c.sortOpt }
func (c runningQueriesColumn) SortLabel() string   { return c.sortLbl }
func (c runningQueriesColumn) IsDefaultSort() bool { return c.defaultSort }
func (c runningQueriesColumn) ColumnName() string  { return c.Name }
func (c runningQueriesColumn) SortColumn() string  { return "" }

func runningQueriesColumnSet() funcapi.ColumnSet[runningQueriesColumn] {
	return funcapi.Columns(runningQueriesColumns, func(c runningQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// runningQueriesColumns are the table columns, in display order.
var runningQueriesColumns = []runningQueriesColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "jobId",
			Tooltip:       "Job ID",
			Type:          funcapi.FieldTypeString,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
			UniqueKey:     true,
			Sort:          funcapi.FieldSortAscending,
			Summary:       funcapi.FieldSummaryCount,
		},
		value: func(j Job) any { return fmt.Sprint(j.ID) },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "query",
			Tooltip:       "Query",
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			Sortable:      false,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
			Sticky:        true,
			FullWidth:     true,
			Wrap:          true,
		},
		value: func(j Job) any { return strmutil.TruncateText(j.Info.Query, runningQueriesMaxTextLength) },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          runningQueriesDefaultSort,
			Tooltip:       "Duration",
			Type:          funcapi.FieldTypeDuration,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualBar,
			Transform:     funcapi.FieldTransformDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		value:       func(j Job) any { return j.DurationSec * 1000 },
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Running queries by Duration",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "type",
			Tooltip:       "Type",
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
			Sort:          funcapi.FieldSortAscending,
			Summary:       funcapi.FieldSummaryCount,
		},
		value: func(j Job) any { return j.Type },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "user",
			Tooltip:       "User",
			Type:          funcapi.FieldTypeString,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
			Sort:          funcapi.FieldSortAscending,
			Summary:       funcapi.FieldSummaryCount,
		},
		value: func(j Job) any { return j.Info.User },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "clientAddress",
			Tooltip:       "Client Address",
			Type:          funcapi.FieldTypeString,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
			Sort:          funcapi.FieldSortAscending,
			Summary:       funcapi.FieldSummaryCount,
		},
		value: func(j Job) any { return j.Info.ClientAddress },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "clientPort",
			Tooltip:       "Client Port",
			Type:          funcapi.FieldTypeInteger,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformNumber,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		value: func(j Job) any { return j.Info.ClientPort },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "servers",
			Tooltip:       "Servers",
			Type:          funcapi.FieldTypeString,
			Visible:       false,
			Sortable:      false,
			Filter:        funcapi.FieldFilterMultiselect,
			Visualization: funcapi.FieldVisualValue,
			Transform:     funcapi.FieldTransformText,
		},
		value: func(j Job) any { return strings.Join(j.Servers, ",") },
	},
}
