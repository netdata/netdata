// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectTempdb(ctx context.Context) {
	var userObjects, internalObjects, versionStore, mixedExtents, free int64
	err := c.queryRow(ctx, queryTempdbSpace, "tempdb space",
		&userObjects, &internalObjects, &versionStore, &mixedExtents, &free)
	if err != nil {
		if ctx.Err() == nil {
			c.Limit("mssql:tempdb", 1, time.Hour).Warningf("%v", err)
		}
		return
	}

	c.metrics.instance.tempdbSpace.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{
			float64(userObjects), float64(internalObjects), float64(versionStore), float64(mixedExtents), float64(free),
		},
	})
}
