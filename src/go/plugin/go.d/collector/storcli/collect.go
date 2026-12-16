// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"context"
	"fmt"
)

const (
	driverNameMegaraid = "megaraid_sas"
	driverNameSas      = "mpt3sas"
)

type sample struct {
	driver      string
	controllers map[int]*controllerInfo
	drives      map[driveID]physicalDrive
}

// Check and Collect validate the same commands. Only a successful poll can
// establish the labels and sensor capabilities of a newly seen device.
func (c *Collector) poll(ctx context.Context) (*sample, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := c.queryControllersInfo()
	if err != nil {
		return nil, fmt.Errorf("query controllers: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	first := &resp.Controllers[0].ResponseData
	s := &sample{
		driver:      first.Version.DriverName,
		controllers: make(map[int]*controllerInfo, len(resp.Controllers)),
	}
	switch s.driver {
	case driverNameMegaraid:
		if len(first.PDList) > 0 {
			s.drives, err = c.queryDrivesInfo()
			if err != nil {
				return nil, fmt.Errorf("query MegaRAID drives: %w", err)
			}
		}
	case driverNameSas:
		// SAS controllers need no separate physical drive query.
	default:
		return nil, fmt.Errorf("unknown driver: %s", s.driver)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i := range resp.Controllers {
		info := &resp.Controllers[i].ResponseData
		s.controllers[info.Basics.Controller] = info
	}
	c.updateCharts(s)
	return s, nil
}
