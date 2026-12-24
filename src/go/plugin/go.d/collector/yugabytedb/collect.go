// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

// Every server of a node has its own endpoint: the YB-Master, the YB-TServer, and the YCQL and YSQL API servers.
const (
	serverMaster  = "master"
	serverTServer = "tserver"
	serverYCQL    = "ycql"
	serverYSQL    = "ysql"
)

// Only these servers have RPC services.
var serverTitles = map[string]string{
	serverMaster:  "Master",
	serverTServer: "TServer",
}

func (c *Collector) collect(ctx context.Context) error {
	families, err := c.scrape(ctx)
	if err != nil {
		return err
	}
	services := c.metrics.writeOperations(families)
	c.metrics.connections.write(families)
	return c.addServiceCharts(services)
}

func (c *Collector) scrape(ctx context.Context) (prometheus.MetricFamilies, error) {
	families, err := c.prom.ScrapeContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("scrape YugabyteDB metrics: %w", err)
	}
	if c.serverType == "" {
		if c.serverType = findServerType(families); c.serverType == "" {
			return nil, errors.New("returned metrics aren't YugabyteDB metrics")
		}
	}
	if !hasServerValue(families) {
		return nil, errors.New("no metrics collected")
	}
	return families, nil
}

func findServerType(families prometheus.MetricFamilies) string {
	for _, family := range families {
		for _, metric := range family.Metrics() {
			switch metric.Labels().Get("metric_id") {
			case "yb.master":
				return serverMaster
			case "yb.tabletserver":
				return serverTServer
			case "yb.cqlserver":
				return serverYCQL
			case "yb.ysqlserver":
				return serverYSQL
			}
		}
	}
	return ""
}

func hasServerValue(families prometheus.MetricFamilies) bool {
	for _, family := range families {
		if _, ok := serverValue(family); ok {
			return true
		}
	}
	return false
}

// serverValue returns the value of a counter or a gauge that describes the whole server. Such a family has one sample.
// Families with values of tables, tablets or quantiles have more.
func serverValue(family *prometheus.MetricFamily) (float64, bool) {
	if family == nil || len(family.Metrics()) != 1 {
		return 0, false
	}
	var value float64
	metric := family.Metrics()[0]
	switch {
	case metric.Counter() != nil:
		value = metric.Counter().Value()
	case metric.Gauge() != nil:
		value = metric.Gauge().Value()
	default:
		return 0, false
	}
	return value, !math.IsNaN(value) && !math.IsInf(value, 0)
}
