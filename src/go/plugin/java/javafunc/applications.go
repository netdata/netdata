// SPDX-License-Identifier: GPL-3.0-or-later

package javafunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const applicationsHelp = "Java applications of this host: whether Netdata monitors them, and if not, what to do"

// Application is one row: a JVM and what is currently known about it.
type Application struct {
	Name string
	// Owner is the unit file of the systemd service, or the account outside a service.
	Owner  string
	PID    int
	Status string
	// Detail tells what to do. It has a line for every command.
	Detail     string
	HTTP       string
	Pools      string
	LastSample string
	JAR        string
	// JVM is the value of the label "jvm" in the charts of this JVM.
	JVM string
	// Charts has the contexts of these charts. It is empty when there are none.
	Charts []string
}

// Columns that open the charts of a row.
const (
	columnJVM    = "JVM"
	columnCharts = "ChartContexts"
)

type applicationColumn struct {
	funcapi.ColumnMeta
	value func(Application) any
}

// applicationColumns is the table layout. Its order is the order of the cells. A user
// needs no more than the visible columns to see the state and the next step.
var applicationColumns = []applicationColumn{
	textColumn("Application", "Name of the JAR file without its version", true,
		func(a Application) string { return a.Name }),
	textColumn("Owner", "The systemd service of the application, or its account outside a service", true,
		func(a Application) string { return a.Owner }),
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     "PID",
			Tooltip:  "PID",
			Type:     funcapi.FieldTypeInteger,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterRange,
		},
		value: func(a Application) any { return a.PID },
	},
	textColumn("Status", "Whether Netdata monitors this process", true,
		func(a Application) string { return a.Status }),
	// Without the full width, all visible columns fit next to the filters on common screens.
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:    "Details",
			Tooltip: "What Netdata waits for, or what to do",
			Type:    funcapi.FieldTypeString,
			Visible: true,
			Wrap:    true,
			Filter:  funcapi.FieldFilterMultiselect,
		},
		value: func(a Application) any { return a.Detail },
	},
	textColumn("HTTP", "HTTP requests that the agent has seen", true,
		func(a Application) string { return a.HTTP }),
	textColumn("Pools", "HikariCP pools that the agent has seen", false,
		func(a Application) string { return a.Pools }),
	textColumn("Last sample", "Time of the newest data in UTC", false,
		func(a Application) string { return a.LastSample }),
	textColumn("JAR file", "Name of the JAR file", false,
		func(a Application) string { return a.JAR }),
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      columnJVM,
			Tooltip:   "The name of this JVM in its charts",
			Type:      funcapi.FieldTypeString,
			Sortable:  true,
			UniqueKey: true,
			Filter:    funcapi.FieldFilterMultiselect,
		},
		value: func(a Application) any { return a.JVM },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:    columnCharts,
			Tooltip: "Contexts of the charts of this JVM",
			Type:    funcapi.FieldTypeArray,
			Filter:  funcapi.FieldFilterNone,
		},
		value: func(a Application) any {
			if len(a.Charts) == 0 {
				// The dashboard offers no charts then.
				return nil
			}
			return a.Charts
		},
	},
}

func textColumn(name, tooltip string, visible bool, value func(Application) string) applicationColumn {
	return applicationColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     name,
			Tooltip:  tooltip,
			Type:     funcapi.FieldTypeString,
			Visible:  visible,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		value: func(a Application) any { return value(a) },
	}
}

// applicationsInfo is the reply to a metadata probe. It carries no rows.
func applicationsInfo() map[string]any {
	return map[string]any{
		"v":               1,
		"type":            "table",
		"status":          200,
		"update_every":    1,
		"has_history":     false,
		"help":            applicationsHelp,
		"accepted_params": []string{},
		"required_params": []string{},
	}
}

func applicationsTable(apps []Application) map[string]any {
	rows := make([][]any, 0, len(apps))
	for _, app := range apps {
		row := make([]any, 0, len(applicationColumns))
		for _, col := range applicationColumns {
			row = append(row, col.value(app))
		}
		rows = append(rows, row)
	}

	table := applicationsInfo()
	columns := funcapi.Columns(applicationColumns, applicationColumn.meta).BuildColumns()
	// The dashboard reads this column, but never shows it.
	columns[columnCharts].(map[string]any)["dummy"] = true
	table["columns"] = columns
	table["row_charts"] = map[string]any{
		"label":           "jvm",
		"column":          columnJVM,
		"contexts_column": columnCharts,
	}
	table["default_sort_column"] = "Application"
	table["data"] = rows
	return table
}

func (c applicationColumn) meta() funcapi.ColumnMeta { return c.ColumnMeta }
