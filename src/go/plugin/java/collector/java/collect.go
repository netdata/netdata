// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"time"
)

// sourceMaxAge is how long after its export a JVM still counts as reporting.
const sourceMaxAge = 5 * time.Second

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !c.LiveInstrumentation {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.metrics.writeCycle(c.ingress.Collect(c.now(), sourceMaxAge))
	return nil
}
