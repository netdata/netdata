// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"time"
)

func (c *Collector) collectTempdb(ctx context.Context) {
	var userObjects, internalObjects, versionStore, mixedExtents, free int64
	err := c.queryRow(ctx, queryTempdbSpace, "tempdb space",
		&userObjects, &internalObjects, &versionStore, &mixedExtents, &free)
	if err != nil {
		c.metrics.instance.tempdbSpace.ObserveOptional(nil)
		if ctx.Err() == nil {
			c.Limit("mssql:tempdb", 1, time.Hour).Warningf("%v", err)
		}
		return
	}

	c.metrics.instance.tempdbSpace.ObserveOptional(map[string]float64{
		"user_objects":     float64(userObjects),
		"internal_objects": float64(internalObjects),
		"version_store":    float64(versionStore),
		"other":            float64(mixedExtents),
		"free":             float64(free),
	})
}
