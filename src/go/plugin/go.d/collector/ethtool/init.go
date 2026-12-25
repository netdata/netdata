// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ethtool

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

// initModules creates the module of each interface and the template set with one chart entry per interface.
func (c *Collector) initModules(ifaces []string) error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode optical module charts: %w", err)
	}

	entries := make([]chartengine.TemplateEntry, 0, len(ifaces))
	modules := make([]*opticalModule, 0, len(ifaces))
	for _, iface := range ifaces {
		// The planner routes series by metric name. Hex-encoding the interface name keeps metric names valid and
		// distinct for every interface name (eth.1 and eth_1).
		metricPrefix := fmt.Sprintf("iface_%x", iface)
		entries = append(entries, moduleTemplate(spec, iface, metricPrefix))
		modules = append(modules, &opticalModule{
			iface: iface,
			meter: c.store.Write().SnapshotMeter(metricPrefix).WithLabels(metrix.Label{
				Key:   "iface",
				Value: iface,
			}),
		})
	}

	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
		Entries: entries,
	})
	if err != nil {
		return fmt.Errorf("compile optical module charts: %w", err)
	}
	c.modules, c.templates = modules, templates
	return nil
}

func (c *Collector) initEthtool() ethtoolCLI {
	return &ndsudoEthtool{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}
