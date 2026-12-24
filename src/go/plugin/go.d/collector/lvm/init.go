// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

func (c *Collector) initCharts() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode thin pool charts: %w", err)
	}
	set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{})
	if err != nil {
		return fmt.Errorf("initialize thin pool charts: %w", err)
	}
	c.poolCharts = spec
	c.templates = set
	clear(c.pools)
	return nil
}
