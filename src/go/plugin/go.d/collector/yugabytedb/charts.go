// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// Keep the chart ordering of the original collector. Latency and traffic
// immediately follow their operation count.
const (
	prioMasterClientOps            = chartengine.Priority
	prioMasterDdlOps               = chartengine.Priority + 2
	prioServiceOps                 = chartengine.Priority + 4
	prioConsensusOps               = chartengine.Priority + 7
	prioYCQLStatements             = chartengine.Priority + 10
	prioYSQLConnectionUsage        = chartengine.Priority + 12
	prioYSQLActiveConnections      = chartengine.Priority + 13
	prioYSQLEstablishedConnections = chartengine.Priority + 14
	prioYSQLOverLimitConnections   = chartengine.Priority + 15
	prioYSQLStatements             = chartengine.Priority + 16
)

func baseTemplate() chartengine.TemplateEntry {
	return chartengine.TemplateEntry{
		ID:               "base",
		ContextNamespace: "yugabytedb",
		Groups: []charttpl.Group{
			operationCharts{
				prefix:       "master_client",
				family:       "master client ops",
				title:        "Master Client Operations",
				latencyTitle: "Master Client Operation Latency",
				priority:     prioMasterClientOps,
			}.group(),
			operationCharts{
				prefix:       "master_ddl",
				family:       "ddl ops",
				title:        "Master DDL Operations",
				latencyTitle: "Master DDL Operations Latency",
				priority:     prioMasterDdlOps,
			}.group(),
			statementGroup("ycql", prioYCQLStatements),
			connectionGroup(),
			statementGroup("ysql", prioYSQLStatements),
		},
	}
}

// A service contributes to the context and title, so a newly discovered service
// needs its own native entry. New operations within it use the same templates.
func (c *Collector) addServiceTemplates(role string, services map[string]bool) error {
	entries := c.templates.Entries()
	for _, service := range slices.Sorted(maps.Keys(services)) {
		entries = append(entries, chartengine.TemplateEntry{
			ID:               "service_" + service,
			ContextNamespace: "yugabytedb",
			Groups:           []charttpl.Group{serviceGroup(role, service)},
		})
	}
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile service charts: %w", err)
	}
	c.templates = set
	return nil
}

func serviceGroup(server, service string) charttpl.Group {
	role, title := srvTypeTServer, "TServer"
	if server == srvTypeMaster {
		role, title = srvTypeMaster, "Master"
	}
	name := service
	family := role + " svc operations"
	priority := prioServiceOps
	if service == consensusService {
		name = "Consensus"
		family = role + " consensus operations"
		priority = prioConsensusOps
	}
	title += " " + name
	return operationCharts{
		prefix:       role + "_" + strings.ToLower(name),
		family:       family,
		title:        title + " Operations",
		latencyTitle: title + " Operation Latency",
		priority:     priority,
		service:      service,
		trafficTitle: title + " Traffic",
	}.group()
}

type operationCharts struct {
	prefix, family                    string
	title, latencyTitle, trafficTitle string
	priority                          int
	service                           string
}

func (op operationCharts) group() charttpl.Group {
	metric := op.prefix
	var filter string
	if op.service != "" {
		metric = "rpc"
		filter = fmt.Sprintf(`{service=%q}`, op.service)
	}
	count, sum := metric+"_count", metric+"_sum"
	group := charttpl.Group{
		Family:  op.family,
		Metrics: []string{count, sum},
		ChartDefaults: &charttpl.ChartDefaults{
			Instances: &charttpl.Instances{
				ByLabels: []string{"operation"},
			},
			// The service selects the context. Only the operation appears as a chart label.
			LabelPromoted: []string{},
		},
		Charts: []charttpl.Chart{
			{
				ID:         op.prefix + "_operations",
				Context:    op.prefix + "_operations",
				Title:      op.title,
				Units:      "ops/s",
				Priority:   op.priority,
				Algorithm:  "incremental",
				Dimensions: []charttpl.Dimension{{Selector: count + filter, Name: "operations"}},
			},
			{
				ID:         op.prefix + "_latency",
				Context:    op.prefix + "_operations_latency",
				Title:      op.latencyTitle,
				Units:      "microseconds",
				Priority:   op.priority + 1,
				Algorithm:  "incremental",
				Dimensions: []charttpl.Dimension{{Selector: sum + filter, Name: "latency"}},
			},
		},
	}
	if op.service == "" {
		return group
	}
	group.Metrics = append(group.Metrics, "rpc_received", "rpc_sent")
	group.Charts = append(group.Charts, charttpl.Chart{
		ID:        op.prefix + "_traffic",
		Context:   op.prefix + "_traffic",
		Title:     op.trafficTitle,
		Units:     "bytes/s",
		Type:      "area",
		Priority:  op.priority + 2,
		Algorithm: "incremental",
		Dimensions: []charttpl.Dimension{
			{Selector: "rpc_received" + filter, Name: "received"},
			{Selector: "rpc_sent" + filter, Name: "sent"},
		},
	})
	return group
}

func statementGroup(server string, priority int) charttpl.Group {
	title := strings.ToUpper(server) + " SQL Statements"
	return charttpl.Group{
		Family:  server + " statements",
		Metrics: []string{server + "_count", server + "_sum"},
		ChartDefaults: &charttpl.ChartDefaults{
			Instances: &charttpl.Instances{
				ByLabels: []string{"statement"},
			},
		},
		Charts: []charttpl.Chart{
			{
				ID:         server + "_sql_statements",
				Context:    server + "_sql_statements",
				Title:      title,
				Units:      "statements/s",
				Priority:   priority,
				Algorithm:  "incremental",
				Dimensions: []charttpl.Dimension{{Selector: server + "_count", Name: "statements"}},
			},
			{
				ID:         server + "_sql_latency",
				Context:    server + "_sql_statements_latency",
				Title:      title + " Latency",
				Units:      "microseconds",
				Priority:   priority + 1,
				Algorithm:  "incremental",
				Dimensions: []charttpl.Dimension{{Selector: server + "_sum", Name: "latency"}},
			},
		},
	}
}

func connectionGroup() charttpl.Group {
	return charttpl.Group{
		Family: "connections",
		Metrics: []string{
			"connections_available",
			"connections_used",
			"connections_active",
			"connections_established",
			"connections_over_limit",
		},
		Charts: []charttpl.Chart{
			{
				ID:       "ysql_connections_usage",
				Context:  "ysql_connection_usage",
				Title:    "YSQL Connections Usage",
				Units:    "connections",
				Type:     "stacked",
				Priority: prioYSQLConnectionUsage,
				Dimensions: []charttpl.Dimension{
					{Selector: "connections_available", Name: "available"},
					{Selector: "connections_used", Name: "used"},
				},
			},
			{
				ID:         "ysql_active_connections",
				Context:    "ysql_active_connections",
				Title:      "YSQL Active Connections",
				Units:      "connections",
				Priority:   prioYSQLActiveConnections,
				Dimensions: []charttpl.Dimension{{Selector: "connections_active", Name: "active"}},
			},
			{
				ID:       "ysql_established_connections",
				Context:  "ysql_established_connections",
				Title:    "YSQL Established Connections",
				Units:    "connections/s",
				Priority: prioYSQLEstablishedConnections,
				// Preserve the absolute dimension even though the source reports a total.
				Dimensions: []charttpl.Dimension{{Selector: "connections_established", Name: "established"}},
			},
			{
				ID:         "ysql_over_limit_connections",
				Context:    "ysql_over_limit_connections",
				Title:      "YSQL Rejected Over Limit Connections",
				Units:      "rejects/s",
				Priority:   prioYSQLOverLimitConnections,
				Algorithm:  "incremental",
				Dimensions: []charttpl.Dimension{{Selector: "connections_over_limit", Name: "over_limit"}},
			},
		},
	}
}
