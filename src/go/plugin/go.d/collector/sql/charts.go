// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

const queryDurationMetric = "query_duration"

// metricBlockCharts builds the charts of one metric block. The block counts its dimensions
// over all charts in configuration order, and so does this function.
func metricBlockCharts(driver string, block *metricBlock, cfg MetricBlockConfig) charttpl.Group {
	var group charttpl.Group
	for _, chartCfg := range cfg.Charts {
		chart := charttpl.Chart{
			ID:            metricChartID(driver, cfg.ID, chartCfg.Context),
			Context:       driver + "_" + chartCfg.Context,
			Title:         chartCfg.Title,
			Family:        chartCfg.Family,
			Units:         chartCfg.Units,
			Type:          chartType(chartCfg.Type),
			Algorithm:     chartAlgorithm(chartCfg.Algorithm),
			LabelPromoted: block.staticLabelNames(),
			// A missing SQL row does not establish that the instance is gone.
			Lifecycle: &charttpl.Lifecycle{
				ExpireAfterCycles: new(0),
			},
		}
		if len(block.rowLabels) > 0 {
			chart.Instances = &charttpl.Instances{
				ByLabels: block.rowLabelNames(),
			}
		}
		for _, dimCfg := range chartCfg.Dims {
			metric := block.dims[len(group.Metrics)].metric
			group.Metrics = append(group.Metrics, metric)
			chart.Dimensions = append(chart.Dimensions, charttpl.Dimension{
				Selector: metric,
				Name:     dimCfg.Name,
			})
		}
		group.Charts = append(group.Charts, chart)
	}
	return group
}

func queryDurationCharts(driver string) charttpl.Group {
	return charttpl.Group{
		Family:  "Query/Timings",
		Metrics: []string{queryDurationMetric},
		Charts: []charttpl.Chart{{
			ID:       driver + "_query_time",
			Context:  driver + "_query_time",
			Title:    "SQL query execution time",
			Units:    "ms",
			Priority: chartengine.Priority + 1,
			Instances: &charttpl.Instances{
				ByLabels: []string{"query_id"},
			},
			Dimensions: []charttpl.Dimension{{
				Selector: queryDurationMetric,
				Name:     "duration",
			}},
		}},
	}
}

// An underscore separates the block, context and instance parts of a chart ID. Escaping it
// inside the parts keeps two configured charts from sharing an ID.
var chartIDEscaper = strings.NewReplacer("-", "--", "_", "-u", ".", "-d", " ", "-s", "'", "-q", "\\", "-b")

func metricChartID(driver, blockID, context string) string {
	return driver + "_metric_" + chartIDEscaper.Replace(blockID) + "_" + chartIDEscaper.Replace(context)
}

// chartType returns an empty string, the line chart default, for any other type.
func chartType(name string) string {
	switch name {
	case "area", "stacked", "heatmap":
		return name
	}
	return ""
}

// chartAlgorithm returns an empty string, the absolute default, for any unknown algorithm.
func chartAlgorithm(name string) string {
	if chartengine.Algorithm(name).Valid() {
		return name
	}
	return ""
}
