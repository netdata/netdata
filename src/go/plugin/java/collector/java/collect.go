// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/java/host"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if host.Load(c.Load.Normalized()) == host.LoadNever {
		// The job accepts no data, also when a JVM has the agent.
		return nil
	}
	sample := c.registration.Collect()
	c.metrics.forget(sample.Ended)
	c.metrics.writeCycle(sample.Exports)
	c.metrics.writeJVMs(c.target(), sample.JVMs)
	c.registration.SetCharts(c.metrics.contexts())
	return nil
}
