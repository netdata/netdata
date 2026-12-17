// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

func (c *Collector) scrape(ctx context.Context) (prometheus.Series, error) {
	series, err := c.prom.ScrapeSeries(ctx)
	if err != nil {
		return nil, fmt.Errorf("scrape CockroachDB metrics: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(series.FindByName("sql_restart_savepoint_count_internal")) == 0 {
		return nil, errors.New("returned metrics aren't CockroachDB metrics")
	}
	if !hasMetrics(series) {
		return nil, errors.New("no metrics collected")
	}
	return series, nil
}

func hasMetrics(series prometheus.Series) bool {
	for _, names := range [][]string{gaugeNames, counterNames} {
		for _, name := range names {
			if len(series.FindByName(name)) != 0 {
				return true
			}
		}
	}
	// These two statement counts also identify a supported scrape, but have no chart.
	return len(series.FindByName("sql_misc_count")) != 0 || len(series.FindByName("sql_misc_started_count")) != 0
}

const precision = 1000

func (m *collectorMetrics) write(series prometheus.Series) {
	for name, gauge := range m.gauges {
		if value, ok := sumMetric(series, name); ok {
			gauge.Observe(value)
		}
	}
	for name, counter := range m.counters {
		if value, ok := sumMetric(series, name); ok {
			counter.ObserveTotal(value)
		}
	}

	m.writeCapacity(series)
	hits, hasHits := sumMetric(series, "rocksdb_block_cache_hits")
	misses, hasMisses := sumMetric(series, "rocksdb_block_cache_misses")
	if hasHits && hasMisses {
		m.cacheHitRate.Observe(percentage(hits, hits+misses))
	}
	total, hasTotal := sumMetric(series, "replicas")
	quiescent, hasQuiescent := sumMetric(series, "replicas_quiescent")
	if hasTotal && hasQuiescent {
		m.activeReplicas.Observe(total - quiescent)
	}
}

func (m *collectorMetrics) writeCapacity(series prometheus.Series) {
	available, hasAvailable := sumMetric(series, "capacity_available")
	used, hasUsed := sumMetric(series, "capacity_used")
	if !hasAvailable || !hasUsed {
		return
	}
	usable := available + used
	m.usableCapacity.Observe(usable)
	m.usableUsedPercent.Observe(percentage(used, usable))
	if total, ok := sumMetric(series, "capacity"); ok {
		unusable := total - usable
		m.unusableCapacity.Observe(unusable)
		m.usedPercent.Observe(percentage(unusable+used, total))
	}
}

// The endpoint reports per-store series. Calculate node-wide ratios from their totals.
func sumMetric(series prometheus.Series, name string) (float64, bool) {
	samples := series.FindByName(name)
	if len(samples) == 0 {
		return 0, false
	}
	// Scale each fractional sample before summing. The order affects truncation
	// at integer boundaries, especially for CPU fractions converted to percent.
	switch name {
	case "sys_cpu_user_percent", "sys_cpu_sys_percent", "sys_cpu_combined_percent_normalized":
		return sumSamples(samples, precision) * 100, true
	case "rebalancing_queriespersecond", "rebalancing_writespersecond":
		return sumSamples(samples, precision), true
	default:
		return sumSamples(samples, 1), true
	}
}

func sumSamples(samples prometheus.Series, scale float64) float64 {
	var total float64
	for _, sample := range samples {
		total += sample.Value * scale
	}
	return total
}

func percentage(part, total float64) float64 {
	if total == 0 {
		return 0
	}
	return part / total * 100 * precision
}
