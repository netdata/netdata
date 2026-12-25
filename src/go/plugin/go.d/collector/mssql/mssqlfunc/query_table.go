// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

// queryTableRow is a row of Top Queries or Query History.
type queryTableRow struct {
	values    []any // in the order of the columns
	id        string
	statement string // for the links of the row
	plan      any    // of the last execution, nil when it is not known
}

// queryTableResponse returns the notices and the rows, which are in the order of the column sort. The dashboard ignores
// the message of a response with rows, and keeps the order of rows that it cannot sort itself. So notices are rows, and
// come first.
func queryTableResponse(
	cols []queryColumn,
	sort string,
	sortParam funcapi.ParamConfig,
	notices []string,
	rows []queryTableRow,
) *funcapi.FunctionResponse {
	cs := funcapi.Columns(cols, func(c queryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	columns := cs.BuildColumns()
	addRowColumns(columns, cs.Len())
	columns[statementIDColumn] = linkColumn(cs.Len()+2, "Statement ID")
	columns[planIDColumn] = linkColumn(cs.Len()+3, "Plan ID")

	data := make([][]any, 0, len(notices)+len(rows))
	text := queryColumnIndex(cols, queryColumnText)
	for i, notice := range notices {
		values := make([]any, len(cols), len(cols)+4)
		values[text] = notice
		data = append(data, append(values, rowSeverity("warning"), fmt.Sprintf("warning:%d", i), noStatementID, nil))
	}
	for _, row := range rows {
		data = append(data, append(row.values, rowSeverity("normal"), row.id, row.statement, row.plan))
	}
	return &funcapi.FunctionResponse{
		Status:            200,
		Columns:           columns,
		Data:              data,
		DefaultSortColumn: cols[queryColumnIndex(cols, sort)].Name,
		RequiredParams:    []funcapi.ParamConfig{sortParam},
		ChartingConfig:    cs.BuildCharting(),
	}
}

// querySortColumn returns the ID of the column to sort by. Without a choice it is the default one, or the first when
// the server does not have that. It is false for a column that the server does not have or does not sort by.
func querySortColumn(choice string, cols []queryColumn) (string, bool) {
	first := ""
	for _, col := range cols {
		switch {
		case !col.sortChoice:
		case choice == col.id, choice == "" && col.IsDefaultSort():
			return col.id, true
		case first == "":
			first = col.id
		}
	}
	return first, choice == "" && first != ""
}

type queryRowScanner interface {
	sqlquery.RowScanner
	Err() error
}

// scanQueryColumns reads all rows of a result that has these columns, followed by some whole numbers.
func scanQueryColumns(rows queryRowScanner, cols []queryColumn, numbers int) ([][]any, error) {
	specs := make([]sqlquery.ScanColumnSpec, 0, len(cols)+numbers)
	for _, col := range cols {
		specs = append(specs, col.scanSpec())
	}
	for range numbers {
		specs = append(specs, sqlquery.ScanColumnSpec{
			Type: sqlquery.ScanValueInteger,
		})
	}
	data, err := sqlquery.ScanTypedRows(rows, specs)
	if err != nil {
		return nil, err
	}
	return data, rows.Err()
}
