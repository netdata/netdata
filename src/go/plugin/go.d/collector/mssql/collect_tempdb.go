// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import "context"

func (c *Collector) collectTempdb(ctx context.Context) error {
	var userObjects, internalObjects, versionStore, mixedExtents, free int64
	err := c.queryRow(ctx, queryTempdbSpace, "tempdb space",
		&userObjects, &internalObjects, &versionStore, &mixedExtents, &free)
	if err != nil {
		return err
	}

	c.metrics.instance.tempdbSpace.ObserveOptional(map[string]float64{
		"user_objects":     float64(userObjects),
		"internal_objects": float64(internalObjects),
		"version_store":    float64(versionStore),
		"other":            float64(mixedExtents),
		"free":             float64(free),
	})
	return nil
}
