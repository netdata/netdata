// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of a log and, in the groups with the families below, the charts of one configured URL
// pattern or custom field. Each pattern and field gets its own copy of the group: a static template cannot put its name
// into the chart title, family or context, or use its units and divisor.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

const (
	urlPatternFamily         = "url ptn {{pattern_name}}"
	customFieldFamily        = "custom field ptn"
	customTimeFieldFamily    = "custom time field"
	customNumericFieldFamily = "custom numeric fields"
)

// The metric names of a pattern or field have its index, because its name can have characters that a metric name cannot.
func urlPatternMetricPrefix(i int) string         { return fmt.Sprintf("url_pattern_%d_", i) }
func customFieldMetricPrefix(i int) string        { return fmt.Sprintf("custom_field_%d_", i) }
func customTimeFieldMetricPrefix(i int) string    { return fmt.Sprintf("custom_time_field_%d_", i) }
func customNumericFieldMetricPrefix(i int) string { return fmt.Sprintf("custom_numeric_field_%d_", i) }

func buildChartTemplate(cfg Config) (string, error) {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return "", err
	}

	groups := make([]charttpl.Group, 0, len(spec.Groups))
	for _, group := range spec.Groups {
		switch group.Family {
		case urlPatternFamily:
			for i, p := range cfg.URLPatterns {
				groups = append(groups, copyGroup(group, urlPatternMetricPrefix(i), "{{pattern_name}}", p.Name))
			}
		case customFieldFamily:
			for i, f := range cfg.CustomFields {
				groups = append(groups, copyGroup(group, customFieldMetricPrefix(i), "{{field_name}}", f.Name))
			}
		case customTimeFieldFamily:
			for i, f := range cfg.CustomTimeFields {
				g := copyGroup(group, customTimeFieldMetricPrefix(i), "{{field_name}}", f.Name)
				setFieldOrder(g, i)
				groups = append(groups, g)
			}
		case customNumericFieldFamily:
			for i, f := range cfg.CustomNumericFields {
				g := copyGroup(group, customNumericFieldMetricPrefix(i), "{{field_name}}", f.Name, "{{units}}", f.Units)
				setDivisor(g, f.Divisor)
				groups = append(groups, g)
			}
		default:
			groups = append(groups, group)
		}
	}
	spec.Groups = groups
	return spec.MarshalTemplate()
}

// copyGroup returns the charts of one pattern or field: a copy of group that reads the metrics with metricPrefix.
// The placeholders are pairs of a placeholder and its value.
func copyGroup(group charttpl.Group, metricPrefix string, placeholders ...string) charttpl.Group {
	replacer := strings.NewReplacer(placeholders...)

	group = group.Clone()
	group.Family = replacer.Replace(group.Family)
	for i, metric := range group.Metrics {
		group.Metrics[i] = metricPrefix + metric
	}
	for i := range group.Charts {
		chart := &group.Charts[i]
		for _, text := range []*string{&chart.ID, &chart.Context, &chart.Title, &chart.Units} {
			*text = replacer.Replace(*text)
		}
		for j := range chart.Dimensions {
			dim := &chart.Dimensions[j]
			dim.Selector = metricPrefix + dim.Selector
		}
	}
	return group
}

// setFieldOrder keeps the charts of custom time fields in the order of the configuration.
func setFieldOrder(group charttpl.Group, index int) {
	for i := range group.Charts {
		group.Charts[i].Priority += index
	}
}

func setDivisor(group charttpl.Group, divisor int) {
	for i := range group.Charts {
		for j := range group.Charts[i].Dimensions {
			group.Charts[i].Dimensions[j].Options = &charttpl.DimensionOptions{
				Divisor: divisor,
			}
		}
	}
}
