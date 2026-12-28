// SPDX-License-Identifier: GPL-3.0-or-later

package javafunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const applicationsHelp = "Java applications with their jobs, monitoring status and fresh HTTP and HikariCP coverage"

// Application is one row: a JVM and what is currently known about it.
type Application struct {
	Name string
	// Job is empty when no running job monitors the application.
	Job string
	// Service is the systemd service. Account is only set outside a service.
	Service    string
	Account    string
	JAR        string
	Instance   string
	PID        int
	Status     string
	HTTP       string
	Pools      string
	LastSample string
	// Restart is set when only a restart removes instrumentation that was or may have been loaded.
	Restart bool
	Detail  string
}

type applicationColumn struct {
	funcapi.ColumnMeta
	value func(Application) any
}

// applicationColumns is the table layout. Its order is the order of the cells.
var applicationColumns = []applicationColumn{
	textColumn("Application", true, func(a Application) string { return a.Name }),
	textColumn("Job", true, func(a Application) string { return a.Job }),
	textColumn("Service", true, func(a Application) string { return a.Service }),
	textColumn("Account", true, func(a Application) string { return a.Account }),
	textColumn("JAR file", true, func(a Application) string { return a.JAR }),
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "Instance",
			Tooltip:   "Instance",
			Type:      funcapi.FieldTypeString,
			Sortable:  true,
			UniqueKey: true,
			Filter:    funcapi.FieldFilterMultiselect,
		},
		value: func(a Application) any { return a.Instance },
	},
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
	textColumn("Status", true, func(a Application) string { return a.Status }),
	textColumn("HTTP", true, func(a Application) string { return a.HTTP }),
	textColumn("Pools", true, func(a Application) string { return a.Pools }),
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     "Last sample",
			Tooltip:  "Newest observed source sample in UTC",
			Type:     funcapi.FieldTypeString,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		value: func(a Application) any { return a.LastSample },
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     "Restart to unload",
			Tooltip:  "Restart the application, without the launch option of Netdata, to remove instrumentation that was or may have been loaded",
			Type:     funcapi.FieldTypeBoolean,
			Visible:  true,
			Sortable: true,
			Filter:   funcapi.FieldFilterMultiselect,
		},
		value: func(a Application) any { return a.Restart },
	},
	textColumn("Details", false, func(a Application) string { return a.Detail }),
}

func textColumn(name string, visible bool, value func(Application) string) applicationColumn {
	return applicationColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:     name,
			Tooltip:  name,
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
	table["columns"] = funcapi.Columns(applicationColumns, applicationColumn.meta).BuildColumns()
	table["default_sort_column"] = "Application"
	table["data"] = rows
	return table
}

func (c applicationColumn) meta() funcapi.ColumnMeta { return c.ColumnMeta }
