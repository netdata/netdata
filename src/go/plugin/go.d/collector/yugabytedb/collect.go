// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

const (
	srvTypeMaster  = "master"
	srvTypeTServer = "tserver"
	srvTypeCQL     = "ycql"
	srvTypeSQL     = "ysql"
)

// Check and Collect both discover operations. Only Collect publishes readings.
func (c *Collector) scrape(ctx context.Context) (prometheus.MetricFamilies, error) {
	families, err := c.prom.ScrapeContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("scrape YugabyteDB metrics: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	role := c.srvType
	if role == "" {
		role = serverType(families)
		if role == "" {
			return nil, errors.New("could not determine server type")
		}
	}
	if err := c.discover(families, role); err != nil {
		return nil, err
	}
	c.srvType = role
	return families, nil
}

// Publish new operations only after their service templates compile. On a
// normal scrape all counts are already known and the template set stays put.
func (c *Collector) discover(families prometheus.MetricFamilies, role string) error {
	var hasSamples bool
	operations := make(map[string]operation)
	services := make(map[string]bool)
	for name, mf := range families {
		if len(mf.Metrics()) != 1 {
			continue
		}
		if !hasSamples {
			_, hasSamples = sample(mf)
		}
		base, ok := strings.CutSuffix(name, "_count")
		if !ok {
			continue
		}
		if _, known := c.metrics.operations[name]; known {
			continue
		}
		op, service := c.metrics.bindOperation(base)
		if op.gauge == nil {
			continue
		}
		operations[name] = op
		if service != "" && !c.metrics.services[service] {
			services[service] = true
		}
	}
	if !hasSamples {
		return errors.New("no metrics collected")
	}
	if len(services) > 0 {
		if err := c.addServiceTemplates(role, services); err != nil {
			return err
		}
		maps.Copy(c.metrics.services, services)
	}
	maps.Copy(c.metrics.operations, operations)
	return nil
}

func serverType(families prometheus.MetricFamilies) string {
	for _, mf := range families {
		for _, m := range mf.Metrics() {
			switch m.Labels().Get("metric_id") {
			case "yb.master":
				return srvTypeMaster
			case "yb.tabletserver":
				return srvTypeTServer
			case "yb.cqlserver":
				return srvTypeCQL
			case "yb.ysqlserver":
				return srvTypeSQL
			}
		}
	}
	return ""
}

// Ignore per-table families and quantiles. The server-wide totals have one sample each.
func sample(mf *prometheus.MetricFamily) (float64, bool) {
	if mf == nil || len(mf.Metrics()) != 1 {
		return math.NaN(), false
	}
	m := mf.Metrics()[0]
	var value float64
	switch {
	case m.Counter() != nil:
		value = m.Counter().Value()
	case m.Gauge() != nil:
		value = m.Gauge().Value()
	default:
		return math.NaN(), false
	}
	if math.IsInf(value, 0) || math.IsNaN(value) {
		return math.NaN(), false
	}
	return value, true
}
