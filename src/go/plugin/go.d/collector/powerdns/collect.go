// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const urlPathLocalStatistics = "/api/v1/servers/localhost/statistics"

// A nil destination probes for any valid statistic, including uncharted ones.
func (c *Collector) readStatistics(ctx context.Context, values map[string]metrix.SampleValue) error {
	stats, err := c.scrapeStatistics(ctx)
	if err != nil {
		return fmt.Errorf("fetch PowerDNS statistics: %w", err)
	}

	var found bool
	for _, s := range stats {
		if s.Type != "StatisticItem" {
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

		// Recursor uses the same endpoint and can return these markers after shared statistics.
		if s.Name == "over-capacity-drops" || s.Name == "tcp-questions" {
			return errors.New("returned metrics aren't PowerDNS Authoritative Server metrics")
		}

		if values == nil {
			found = true
			continue
		}
		if _, ok := values[s.Name]; ok {
			values[s.Name] = float64(v)
			found = true
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !found {
		return errors.New("no metrics collected")
	}
	return nil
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
