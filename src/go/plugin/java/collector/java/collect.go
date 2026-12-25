// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/ingest"
)

func (c *Collector) Collect(ctx context.Context) error {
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
		if target, ok := c.targets[app.Instance]; ok && c.allows(target.UID) {
			published = append(published, app)
		}
	}
	c.metrics.writeCycle(published)
	return nil
}
