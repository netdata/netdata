// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
	"github.com/netdata/netdata/go/plugins/pkg/prometheus/selector"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	metricYSQLConnections          = "yb_ysqlserver_connection_total"
	metricYSQLMaxConnections       = "yb_ysqlserver_max_connection_total"
	metricYSQLActiveConnections    = "yb_ysqlserver_active_connection_total"
	metricYSQLNewConnections       = "yb_ysqlserver_new_connection_total"
	metricYSQLOverLimitConnections = "yb_ysqlserver_connection_over_limit_total"
)

// A server returns thousands of metrics, most of them for single tables and tablets.
// https://docs.yugabyte.com/stable/launch-and-manage/monitor-and-alert/metrics/
var scrapedMetrics = selector.Expr{
	Allow: []string{
		"handler_latency_yb_master_MasterClient_*",
		"handler_latency_yb_master_MasterDdl_*",

		"handler_latency_yb_tserver_*",
		"service_request_bytes_yb_tserver_*",
		"service_response_bytes_yb_tserver_*",

		"handler_latency_yb_consensus_ConsensusService_*",
		"service_request_bytes_yb_consensus_ConsensusService_*",
		"service_response_bytes_yb_consensus_ConsensusService_*",

		"handler_latency_yb_cqlserver_SQLProcessor_*",
		"handler_latency_yb_ysqlserver_SQLProcessor_*",

		metricYSQLConnections,
		metricYSQLMaxConnections,
		metricYSQLActiveConnections,
		metricYSQLNewConnections,
		metricYSQLOverLimitConnections,

		// It has no chart. A server that reports nothing else yet is still a YugabyteDB server.
		"hybrid_clock_skew",
	},
}

func (c *Collector) initPrometheusClient(ctx context.Context) (prometheus.Prometheus, error) {
	sr, err := scrapedMetrics.Parse()
	if err != nil {
		return nil, err
	}
	client, err := web.NewHTTPClient(ctx, c.ClientConfig)
	if err != nil {
		return nil, err
	}
	return prometheus.NewWithSelector(client, c.RequestConfig, sr), nil
}
