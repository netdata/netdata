// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.registration == nil {
		return nil
	}
	apps, ended := c.registration.Collect()
	c.metrics.forget(ended)
	c.metrics.writeCycle(apps)
	return nil
}
