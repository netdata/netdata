// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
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
	var published []ingest.Application
	for _, app := range c.ingress.Collect(c.now(), sourceMaxAge) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target, ok := c.targets[app.Instance]; ok && c.selects(target.Process) {
			published = append(published, app)
		}
	}
	c.metrics.writeCycle(published)
	return nil
}
