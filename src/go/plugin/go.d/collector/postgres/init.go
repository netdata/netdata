// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

func (c *Collector) validateConfig() error {
	if c.DSN == "" {
		return errors.New("DSN not set")
	}
	if c.MaxDBTables < 0 || c.MaxDBIndexes < 0 {
		return errors.New("max_db_tables and max_db_indexes must be non-negative")
	}
	return nil
}

func (c *Collector) initDBSelector() (matcher.Matcher, error) {
	if c.DBSelector == "" {
		return nil, nil
	}

	return matcher.NewSimplePatternsMatcher(c.DBSelector)
}

// buildChartTemplate returns charts.yaml with one dimension per configured histogram bucket ahead of the "+Inf" one;
// dimension names come from the job's bucket bounds, so the template is built per job.
func buildChartTemplate(xactBounds, queryBounds []float64) (string, error) {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return "", err
	}
	histograms := map[string][]float64{
		"transactions_duration": xactBounds,
		"queries_duration":      queryBounds,
	}
	var found int
	for gi := range spec.Groups {
		for ci := range spec.Groups[gi].Charts {
			chart := &spec.Groups[gi].Charts[ci]
			bounds, ok := histograms[chart.Context]
			if !ok {
				continue
			}
			found++
			inf := chart.Dimensions[0]
			metric := inf.Selector[:strings.IndexByte(inf.Selector, '{')]
			dims := make([]charttpl.Dimension, 0, len(bounds)+1)
			for i, upper := range bounds {
				dims = append(dims, charttpl.Dimension{
					Selector: fmt.Sprintf(`%s{bucket="%d"}`, metric, i+1),
					Name:     bucketName(upper),
				})
			}
			chart.Dimensions = append(dims, inf)
		}
	}
	if found != len(histograms) {
		return "", fmt.Errorf("found %d of %d histogram charts", found, len(histograms))
	}
	return spec.MarshalTemplate()
}
