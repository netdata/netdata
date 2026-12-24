// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	_ "embed"
	"fmt"
	"net/url"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

//go:embed "charts.yaml"
var chartTemplateYAML string

type inventory struct {
	templates *chartengine.TemplateSet
	pools     map[string]poolMetrics
	vdevs     map[string]metrix.SnapshotMeasureSetGauge
}

// The job commits the store after Collect returns. On an abort, the last
// committed inventory still owns the handles and supplies gaps for a partial scan.
func (c *Collector) reconcileInventory() {
	if c.previous.templates == nil {
		return
	}
	if c.retention.SuccessfulCommits() == c.changedAt {
		c.current = c.previous
	}
	c.previous = inventory{}
}

// Native entries keep tank.one and tank_one separate. A static instance suffix
// would replace dots with underscores and add the two pools' measurements.
func (c *Collector) setCharts(pools map[string]zpoolEntry, vdevs map[string]string) error {
	if c.current.templates != nil && sameNames(pools, c.current.pools) && sameNames(vdevs, c.current.vdevs) {
		return nil
	}

	entries := make([]chartengine.TemplateEntry, 0, len(pools)+len(vdevs))
	poolMeters := make(map[string]poolMetrics, len(pools))
	vdevMeters := make(map[string]metrix.SnapshotMeasureSetGauge, len(vdevs))
	for name := range pools {
		prefix := fmt.Sprintf("pool_%x", name)
		entries = append(entries, c.entry(c.spec.Groups[0], prefix, "zfspool", name))
		m, ok := c.current.pools[name]
		if !ok {
			m = newPoolMetrics(c.store, prefix, name)
		}
		poolMeters[name] = m
	}
	for path := range vdevs {
		prefix := fmt.Sprintf("vdev_%x", path)
		entries = append(entries, c.entry(c.spec.Groups[1], prefix, "vdev", path))
		m, ok := c.current.vdevs[path]
		if !ok {
			m = newVdevMetrics(c.store, prefix, path)
		}
		vdevMeters[path] = m
	}
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile zfspool charts: %w", err)
	}
	c.current = inventory{
		templates: templates,
		pools:     poolMeters,
		vdevs:     vdevMeters,
	}
	return nil
}

func sameNames[A, B any](a map[string]A, b map[string]B) bool {
	if len(a) != len(b) {
		return false
	}
	for name := range a {
		if _, ok := b[name]; !ok {
			return false
		}
	}
	return true
}

func (c *Collector) entry(group charttpl.Group, prefix, kind, name string) chartengine.TemplateEntry {
	// Keep the hierarchy separators in vdev chart IDs and the original names in labels.
	id := kind + "_" + strings.ReplaceAll(url.PathEscape(name), "%2F", "/") + "_"
	g := group.Clone()
	for i, metric := range g.Metrics {
		g.Metrics[i] = prefix + "." + metric
	}
	for i := range g.Charts {
		chart := &g.Charts[i]
		_, suffix, _ := strings.Cut(chart.Context, "_")
		chart.ID = id + suffix
		for j, dim := range chart.Dimensions {
			chart.Dimensions[j].Selector = prefix + "." + dim.Selector
		}
	}
	return chartengine.TemplateEntry{
		ID:               prefix,
		ContextNamespace: c.spec.ContextNamespace,
		Groups:           []charttpl.Group{g},
	}
}
