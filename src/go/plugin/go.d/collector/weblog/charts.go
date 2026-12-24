// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	_ "embed"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed charts.yaml
var baseCharts string

// Only configuration indices enter selectors. Each custom histogram needs
// its own metric name because its bounds are part of the metric descriptor.
func urlPrefix(i int) string     { return fmt.Sprintf("url_%d_", i) }
func fieldMetric(i int) string   { return fmt.Sprintf("field_%d", i) }
func timeMetric(i int) string    { return fmt.Sprintf("time_%d", i) }
func numericMetric(i int) string { return fmt.Sprintf("numeric_%d", i) }

func (c *Collector) chartTemplate() (string, error) {
	if err := c.validateChartConfig(); err != nil {
		return "", err
	}
	if len(c.URLPatterns)+len(c.CustomFields)+len(c.CustomTimeFields)+len(c.CustomNumericFields) == 0 {
		return baseCharts, nil
	}
	spec, err := charttpl.DecodeYAML([]byte(baseCharts))
	if err != nil {
		return "", err
	}
	// These charts share contexts but have configured titles, families,
	// units or scaling. Build the per-job definitions once after detection.
	for i, p := range c.URLPatterns {
		spec.Groups = append(spec.Groups, urlGroup(p.Name, urlPrefix(i)))
	}
	if c.line.hasCustomFields() {
		for i, f := range c.CustomFields {
			spec.Groups = append(spec.Groups, charttpl.Group{
				Family:  "custom field ptn",
				Metrics: []string{fieldMetric(i)},
				Charts: []charttpl.Chart{{
					ID:         "custom_field_" + f.Name + "_requests_by_pattern",
					Context:    "custom_field_pattern_requests",
					Title:      "Custom Field " + f.Name + " Requests By Pattern",
					Units:      "requests/s",
					Type:       "stacked",
					Priority:   70024,
					Dimensions: []charttpl.Dimension{{Selector: fieldMetric(i), NameFromLabel: "pattern"}},
				}},
			})
		}
		for i, f := range c.CustomTimeFields {
			group := summaryGroup(timeMetric(i), "custom time field", charttpl.Chart{
				ID:       "custom_time_field_" + f.Name + "_summary",
				Context:  "custom_time_field_summary",
				Title:    `Custom Time Field "` + f.Name + `" Summary`,
				Units:    "milliseconds",
				Priority: 70025 + i,
			}, 1000)
			if len(f.Histogram) > 0 {
				metric := timeMetric(i) + "_hist_bucket"
				group.Metrics = append(group.Metrics, metric)
				group.Charts = append(group.Charts, charttpl.Chart{
					ID:         "web_log_custom_time_field_histogram_" + f.Name,
					Context:    "custom_time_field_histogram",
					Title:      `Custom Time Field "` + f.Name + `" Histogram`,
					Units:      "observations",
					Type:       "heatmap",
					Priority:   70026 + i,
					Dimensions: []charttpl.Dimension{{Selector: metric}},
				})
			}
			spec.Groups = append(spec.Groups, group)
		}
		for i, f := range c.CustomNumericFields {
			name := "custom_numeric_field_" + f.Name + "_summary"
			spec.Groups = append(spec.Groups, summaryGroup(numericMetric(i), "custom numeric fields", charttpl.Chart{
				ID:       name,
				Context:  name,
				Title:    "Custom Numeric Field Summary",
				Units:    f.Units,
				Priority: 70029,
			}, f.Divisor))
		}
	}
	return spec.MarshalTemplate()
}

func summaryGroup(metric, family string, chart charttpl.Chart, divisor int) charttpl.Group {
	group := charttpl.Group{
		Family: family,
	}
	for _, name := range []string{"min", "max", "avg"} {
		selector := metric + "_" + name
		group.Metrics = append(group.Metrics, selector)
		dim := charttpl.Dimension{
			Selector: selector,
			Name:     name,
		}
		if divisor > 1 {
			dim.Options = &charttpl.DimensionOptions{
				Divisor: divisor,
			}
		}
		chart.Dimensions = append(chart.Dimensions, dim)
	}
	group.Charts = []charttpl.Chart{chart}
	return group
}

func urlGroup(name, prefix string) charttpl.Group {
	id := "url_pattern_" + name + "_"
	group := summaryGroup(prefix+"req_proc_time", "url ptn "+name, charttpl.Chart{
		ID:       id + "request_processing_time",
		Context:  "url_pattern_request_processing_time",
		Title:    "Request Processing Time",
		Units:    "milliseconds",
		Priority: 70031,
	}, 1000)
	group.Metrics = append(
		group.Metrics,
		prefix+"resp_code",
		prefix+"req_method",
		prefix+"bytes_received",
		prefix+"bytes_sent",
	)
	group.Charts = append(group.Charts,
		charttpl.Chart{
			ID:         id + "responses_by_status_code",
			Context:    "url_pattern_status_code_responses",
			Title:      "Responses By Status Code",
			Units:      "responses/s",
			Type:       "stacked",
			Priority:   70028,
			Dimensions: []charttpl.Dimension{{Selector: prefix + "resp_code", NameFromLabel: "code"}},
		},
		charttpl.Chart{
			ID:         id + "requests_by_http_method",
			Context:    "url_pattern_http_method_requests",
			Title:      "Requests By HTTP Method",
			Units:      "requests/s",
			Type:       "stacked",
			Priority:   70029,
			Dimensions: []charttpl.Dimension{{Selector: prefix + "req_method", NameFromLabel: "method"}},
		},
		charttpl.Chart{
			ID:       id + "bandwidth",
			Context:  "url_pattern_bandwidth",
			Title:    "Bandwidth",
			Units:    "kilobits/s",
			Type:     "area",
			Priority: 70030,
			Dimensions: []charttpl.Dimension{
				{
					Selector: prefix + "bytes_received",
					Name:     "received",
					Options: &charttpl.DimensionOptions{
						Multiplier: 8,
						Divisor:    1000,
					},
				},
				{
					Selector: prefix + "bytes_sent",
					Name:     "sent",
					Options: &charttpl.DimensionOptions{
						Multiplier: -8,
						Divisor:    1000,
					},
				},
			},
		})
	return group
}

// V1 rejected duplicate chart and dimension IDs and whitespace in IDs.
func (c *Collector) validateChartConfig() error {
	names := make(map[[2]string]bool)
	check := func(kind, name string) error {
		key := [2]string{kind, name}
		if name == "" || strings.IndexFunc(name, unicode.IsSpace) >= 0 || names[key] {
			return fmt.Errorf("invalid or duplicate %s name", kind)
		}
		names[key] = true
		return nil
	}
	for _, p := range c.URLPatterns {
		if err := check("URL pattern", p.Name); err != nil {
			return err
		}
	}
	if err := checkBounds(c.Histogram); err != nil {
		return err
	}
	if !c.line.hasCustomFields() {
		return nil
	}
	for _, f := range c.CustomFields {
		if err := check("custom field", f.Name); err != nil {
			return err
		}
		for _, p := range f.Patterns {
			if err := check("pattern for "+f.Name, p.Name); err != nil {
				return err
			}
		}
	}
	for _, f := range c.CustomTimeFields {
		if err := check("custom time field", f.Name); err != nil {
			return err
		}
		if err := checkBounds(f.Histogram); err != nil {
			return err
		}
	}
	for _, f := range c.CustomNumericFields {
		if err := check("custom numeric field", f.Name); err != nil {
			return err
		}
	}
	return nil
}

func checkBounds(bounds []float64) error {
	for _, v := range bounds {
		if math.IsInf(v, 0) || math.IsNaN(v) {
			return fmt.Errorf("histogram bounds must be finite")
		}
	}
	return nil
}
