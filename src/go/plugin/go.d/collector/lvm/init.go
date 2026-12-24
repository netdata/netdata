// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
)

func (c *Collector) initLVS() lvsCLI {
	return &ndsudoLVS{
		Logger:  c.Logger,
		timeout: c.Timeout.Duration(),
	}
}

// initCharts loads the charts of one thin pool. The job has no charts until the first poll reports a pool.
func (c *Collector) initCharts() error {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	if err != nil {
		return fmt.Errorf("decode thin pool charts: %w", err)
	}
	c.poolCharts = spec
	return c.setPools(nil)
}
