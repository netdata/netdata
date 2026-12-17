// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

// markerMetric tells a CockroachDB node from other Prometheus endpoints.
const markerMetric = "sql_restart_savepoint_count_internal"

func (c *Collector) collect(ctx context.Context) error {
	series, err := c.scrape(ctx)
	if err != nil {
		return err
	}
	c.metrics.write(series)
	return nil
}

func (c *Collector) scrape(ctx context.Context) (prometheus.Series, error) {
	series, err := c.prom.ScrapeSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("scrape CockroachDB metrics: %w", err)
	}
	if len(series.FindByName(markerMetric)) == 0 {
		return nil, errors.New("returned metrics aren't CockroachDB metrics")
	}
	if !c.metrics.hasAny(series) {
		return nil, errors.New("no metrics collected")
	}
	return series, nil
}
