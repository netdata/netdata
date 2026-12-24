// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

func (c *Collector) initLVS() lvsCLI {
	return &ndsudoLVS{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}

// initCharts loads the charts of one thin pool and starts without pools: the polls add them.
func (c *Collector) initCharts() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode thin pool charts: %w", err)
	}
	templates, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	if err != nil {
		return fmt.Errorf("create an empty chart template set: %w", err)
	}
	c.poolCharts, c.templates = spec, templates
	c.poolGauges = make(map[poolID]metrix.SnapshotMeasureSetGauge)
	return nil
}
