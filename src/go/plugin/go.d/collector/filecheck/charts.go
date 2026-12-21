// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// charts.yaml holds the charts of one file (the first group) and of one directory (the second group). Each monitored
// path gets its own copy as a native template entry: a static template would put the path into chart IDs with dots and
// spaces replaced by underscores, so app.log and app_log would share charts, and a long path would exceed the chart ID
// limit.
//
//go:embed "charts.yaml"
var chartTemplateYAML string

// pathCharts holds the chart groups that every monitored path is given a copy of.
type pathCharts struct {
	namespace string
	file      charttpl.Group
	dir       charttpl.Group
}

func loadPathCharts() (pathCharts, error) {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return pathCharts{}, err
	}
	if len(spec.Groups) != 2 {
		return pathCharts{}, fmt.Errorf("want a file and a directory chart group, got %d groups", len(spec.Groups))
	}
	return pathCharts{
		namespace: spec.ContextNamespace,
		file:      spec.Groups[0],
		dir:       spec.Groups[1],
	}, nil
}

// pathTemplate returns the charts of one path: the group with every metric under metricPrefix and every chart ID ending
// with the path digest.
func pathTemplate(namespace string, group charttpl.Group, metricPrefix, digest string) chartengine.TemplateEntry {
	g := group.Clone()
	for i, metric := range g.Metrics {
		g.Metrics[i] = metricPrefix + "." + metric
	}
	for i := range g.Charts {
		chart := &g.Charts[i]
		chart.ID = namespace + "_" + chart.Context + "_" + digest
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = metricPrefix + "." + dim.Selector
		}
	}
	return chartengine.TemplateEntry{
		ID:               metricPrefix,
		ContextNamespace: namespace,
		Groups:           []charttpl.Group{g},
	}
}

// pathDigest names a path in chart IDs and metric names. A fixed-length hash keeps distinct paths apart and IDs short;
// the path itself is the chart label.
func pathDigest(path string) string {
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:16])
}
