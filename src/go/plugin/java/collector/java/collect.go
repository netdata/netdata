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
	c.mu.Lock()
	defer c.mu.Unlock()
	policy, err := c.policy()
	if err != nil {
		return err
	}
	// Collect may be the only check to see a short exclusion. Discard
	// admission and source baselines together, as the guard would.
	for _, a := range c.credentials {
		if !policy.Allows(a.uid) {
			c.revokeLocked(a.instance)
		}
	}
	var published []ingest.Application
	for _, app := range c.ingress.Collect(c.now(), sourceMaxAge) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target, ok := c.targets[app.Instance]; ok && policy.Allows(target.UID) {
			published = append(published, app)
		}
	}
	c.metrics.writeCycle(published)
	return nil
}
