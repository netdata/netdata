// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/showplan"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// queryPlanOperators is how many operators a response shows. A plan can have thousands.
const queryPlanOperators = 1000

type queryPlanColumn struct {
	funcapi.ColumnMeta
	estimate bool // empty for rows that only group operators
	value    func(o showplan.Operator, totalCost float64) any
}

const (
	queryPlanOrderColumn    = "Order"
	queryPlanParentColumn   = "Parent"
	queryPlanWarningsColumn = "Warnings"
)

// queryPlanColumns are the columns of a plan. Their names are the headers in the dashboard.
var queryPlanColumns = func() []queryPlanColumn {
	fullBar := 100.0
	text := func(name, tooltip string, value func(o showplan.Operator) string) queryPlanColumn {
		return queryPlanColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      name,
				Tooltip:   tooltip,
				Type:      funcapi.FieldTypeString,
				Transform: funcapi.FieldTransformNone,
				Sort:      funcapi.FieldSortAscending,
				Visible:   true,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterNone,
			},
			value: func(o showplan.Operator, _ float64) any {
				return strmutil.TruncateText(value(o), maxQueryTextLength)
			},
		}
	}
	estimate := func(name, tooltip string, decimals int, value func(o showplan.Operator, total float64) any) queryPlanColumn {
		return queryPlanColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:          name,
				Tooltip:       tooltip,
				Type:          funcapi.FieldTypeFloat,
				Transform:     funcapi.FieldTransformNumber,
				DecimalPoints: decimals,
				Sort:          funcapi.FieldSortDescending,
				Sortable:      true,
				Summary:       funcapi.FieldSummaryMax,
				Filter:        funcapi.FieldFilterRange,
			},
			estimate: true,
			value:    value,
		}
	}
	position := func(name, tooltip string, value func(o showplan.Operator) any) queryPlanColumn {
		return queryPlanColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      name,
				Tooltip:   tooltip,
				Type:      funcapi.FieldTypeInteger,
				Transform: funcapi.FieldTransformNone,
				Sort:      funcapi.FieldSortAscending,
				Sortable:  true,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterNone,
			},
			value: func(o showplan.Operator, _ float64) any { return value(o) },
		}
	}

	order := position(
		queryPlanOrderColumn,
		"Position in the plan, from the top",
		func(o showplan.Operator) any { return o.ID },
	)
	order.UniqueKey = true
	operator := text(
		"Operator",
		"The operator as SQL Server Management Studio names it, below the operator that uses its rows",
		func(o showplan.Operator) string { return o.Name },
	)
	operator.Sticky, operator.Wrap = true, true
	operator.TreeParent = queryPlanParentColumn
	cost := estimate(
		"Cost %",
		"Share of this operator alone in the estimated cost of the query. Start with the highest.",
		1,
		func(o showplan.Operator, total float64) any {
			if total <= 0 {
				return 0.0
			}
			return 100 * o.SelfCost / total
		},
	)
	cost.Visible = true
	cost.Units = "%"
	cost.Visualization = funcapi.FieldVisualBar
	cost.Max = &fullBar
	rows := estimate(
		"Est. Rows",
		"Rows that SQL Server expected from this operator in all its executions together. Query Store has no measured rows per operator.",
		1,
		func(o showplan.Operator, _ float64) any { return o.Rows },
	)
	rows.Visible = true
	warnings := text(
		queryPlanWarningsColumn,
		"What SQL Server warns about in this plan, and indexes that it suggests",
		func(o showplan.Operator) string { return strings.Join(o.Warnings, "\n") },
	)
	warnings.FullWidth = true
	object := text(
		"Object",
		"Table, view or function that the operator reads or changes",
		func(o showplan.Operator) string { return o.Object },
	)
	object.Sortable, object.Filter = true, funcapi.FieldFilterMultiselect
	index := text("Index", "Index that the operator uses", func(o showplan.Operator) string { return o.Index })
	index.Sortable, index.Filter = true, funcapi.FieldFilterMultiselect
	details := text(
		"Details",
		"More properties of the operator",
		func(o showplan.Operator) string { return strings.Join(o.Details, "\n") },
	)
	details.Visible = false

	return []queryPlanColumn{
		order,
		operator,
		cost,
		warnings,
		object,
		index,
		text(
			"Conditions",
			"How the operator selects or joins rows. A seek reads only matching rows of an index, a filter checks each row it reads.",
			func(o showplan.Operator) string { return strings.Join(o.Conditions, "\n") },
		),
		rows,
		estimate(
			"Est. Executions",
			"How often SQL Server expected to run this operator, such as once for each outer row of a loop",
			1,
			func(o showplan.Operator, _ float64) any { return o.Executions },
		),
		estimate(
			"Self Cost",
			"Estimated cost of this operator alone. Costs have no unit.",
			4,
			func(o showplan.Operator, _ float64) any { return o.SelfCost },
		),
		estimate(
			"Est. Total Cost",
			"Estimated cost of this operator and everything below it. Costs have no unit.",
			4,
			func(o showplan.Operator, _ float64) any { return o.Cost },
		),
		details,
		position("Depth", "Number of operators above this one", func(o showplan.Operator) any { return o.Depth }),
		position(
			queryPlanParentColumn,
			"Order of the operator that uses the rows of this one",
			func(o showplan.Operator) any {
				if o.Parent == 0 {
					return nil
				}
				return o.Parent
			},
		),
	}
}()

// queryPlanColumnSet returns the columns for a plan. Warnings have a wide column in front, which most plans do not need.
func queryPlanColumnSet(plan *showplan.Plan, limit int) funcapi.ColumnSet[queryPlanColumn] {
	_, omitted := plan.MostExpensive(limit)
	warned := omitted > 0 ||
		slices.ContainsFunc(plan.Operators, func(o showplan.Operator) bool { return len(o.Warnings) > 0 })
	return funcapi.Columns(queryPlanColumns, func(c queryPlanColumn) funcapi.ColumnMeta {
		if c.Name == queryPlanWarningsColumn {
			c.Visible = warned
		}
		return c.ColumnMeta
	})
}

// queryPlanData returns a row for each operator. For a very large plan it returns the most expensive ones, everything
// above them, and a row that tells how many are left out.
func queryPlanData(plan *showplan.Plan, limit int) [][]any {
	operators, omitted := plan.MostExpensive(limit)
	total := plan.TotalCost()
	data := make([][]any, 0, len(operators)+1)
	add := func(o showplan.Operator) {
		row := make([]any, len(queryPlanColumns))
		for i, col := range queryPlanColumns {
			if !col.estimate || o.Estimated {
				row[i] = col.value(o, total)
			}
		}
		data = append(data, row)
	}
	for _, operator := range operators {
		add(operator)
	}
	if omitted > 0 {
		add(showplan.Operator{
			ID:     len(plan.Operators) + 1,
			Parent: 1,
			Depth:  1,
			Name:   formatCount(int64(omitted), "operator is", "operators are") + " not shown",
			Warnings: []string{
				"This plan is very large. The rows show its most expensive operators and everything above them.",
			},
		})
	}
	return data
}
