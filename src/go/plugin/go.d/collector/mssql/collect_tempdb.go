// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"time"
)

// collectTempdb leaves a gap when the space cannot be read.
func (c *Collector) collectTempdb(ctx context.Context) {
	if err := c.collectTempdbSpace(ctx); err != nil && ctx.Err() == nil {
		c.metrics.instance.tempdbSpace.gap()
		c.Limit("mssql:tempdb", 1, time.Hour).Warningf("%v", err)
	}
}

func (c *Collector) collectTempdbSpace(ctx context.Context) error {
	var userObjects, internalObjects, versionStore, mixedExtents, free int64
	err := c.queryRow(ctx, queryTempdbSpace, "tempdb space",
		&userObjects, &internalObjects, &versionStore, &mixedExtents, &free)
	if err != nil {
		return err
	}

	c.metrics.instance.tempdbSpace.observe(float64(userObjects), float64(internalObjects),
		float64(versionStore), float64(mixedExtents), float64(free))
	return nil
}
