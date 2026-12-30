// SPDX-License-Identifier: GPL-3.0-or-later

package java

import "context"

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sample := c.registration.Collect()
	c.metrics.forget(sample.Ended)
	c.metrics.writeCycle(sample.Exports)
	c.metrics.writeJVMs(c.Application, sample.JVMs)
	return nil
}
