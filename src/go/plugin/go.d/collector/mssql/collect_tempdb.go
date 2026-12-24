// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"time"
)

// collectTempdb leaves a gap when the space cannot be read.
func (c *Collector) collectTempdb(ctx context.Context) {
	if err := c.collectTempdbSpace(ctx); err != nil && ctx.Err() == nil {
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

	m := &c.metrics.instance
	m.tempdbUserObjects.Observe(float64(userObjects))
	m.tempdbInternalObjects.Observe(float64(internalObjects))
	m.tempdbVersionStore.Observe(float64(versionStore))
	m.tempdbOther.Observe(float64(mixedExtents))
	m.tempdbFree.Observe(float64(free))
	return nil
}
