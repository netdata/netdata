// SPDX-License-Identifier: GPL-3.0-or-later

package ethtool

import (
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

func (c *Collector) initModules() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode optical module charts: %w", err)
	}

	var entries []chartengine.TemplateEntry
	modules := make(map[string]*opticalModule)
	for iface := range strings.FieldsSeq(c.OpticInterfaces) {
		if modules[iface] != nil {
			continue
		}
		// Encode the name so every interface has a distinct, selector-safe metric prefix.
		prefix := fmt.Sprintf("iface_%x", iface)
		entries = append(entries, moduleTemplate(spec, iface, prefix))
		modules[iface] = &opticalModule{
			meter: c.store.Write().SnapshotMeter(prefix).WithLabels(metrix.Label{
				Key:   "iface",
				Value: iface,
			}),
		}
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
