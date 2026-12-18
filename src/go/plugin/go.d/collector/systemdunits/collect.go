// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"errors"
	"time"
)

func (c *Collector) check(ctx context.Context) error {
	units, err := c.queryUnits(ctx)
	if err != nil {
		return err
	}
	if err := c.refreshUnitFiles(ctx); err != nil {
		return err
	}
	if len(units) == 0 && len(c.unitFiles) == 0 {
		return errors.New("no matching units or unit files")
	}
	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	units, err := c.queryUnits(ctx)
	if err != nil {
		return err
	}

	unitFilesErr := c.refreshUnitFiles(ctx)
	if unitFilesErr != nil {
		// The units are reported without the unit files. If the last unit has just disappeared, the empty list is
		// reported too: it removes the chart of that unit.
		if ctx.Err() != nil || (len(units) == 0 && !c.hadUnits) {
			return unitFilesErr
		}
		c.Limit("systemdunits:list-unit-files", 1, time.Hour).Warning(unitFilesErr)
	}

	c.metrics.writeUnits(units)
	c.hadUnits = len(units) > 0

	if unitFilesErr == nil {
		c.metrics.writeUnitFiles(c.unitFiles)
	} else {
		c.metrics.writeUnitFileGaps(c.unitFiles)
	}
	return nil
}
