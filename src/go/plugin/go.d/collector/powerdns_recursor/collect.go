// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const urlPathLocalStatistics = "/api/v1/servers/localhost/statistics"

func (c *Collector) readStatistics(ctx context.Context) (map[string]metrix.SampleValue, error) {
	stats, err := c.scrapeStatistics(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetch PowerDNS Recursor statistics: %w", err)
	}

	values := newStatisticValues()
	for _, s := range stats {
		if _, ok := values[s.Name]; !ok || s.Type != "StatisticItem" {
			continue
		}

		value, ok := s.Value.(string)
		if !ok {
			c.Debugf("ignoring non-string statistic %q", s.Name)
			continue
		}
		v, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			c.Debugf("ignoring non-integer statistic %q", s.Name)
			continue
		}
		values[s.Name] = float64(v)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Authoritative Server exposes the same endpoint. Both Recursor markers must be valid, even if zero.
	if math.IsNaN(values["over-capacity-drops"]) || math.IsNaN(values["tcp-questions"]) {
		return nil, errors.New("returned metrics aren't PowerDNS Recursor metrics")
	}
	return values, nil
}

func (c *Collector) scrapeStatistics(ctx context.Context) (statisticMetrics, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathLocalStatistics)
	if err != nil {
		return nil, err
	}

	var stats statisticMetrics
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		return nil, err
	}
	return stats, nil
}
