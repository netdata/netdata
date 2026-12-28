// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"bytes"
	"context"
	"fmt"
)

// deviceReport holds the devices that one pair of arcconf reports lists, by device number.
type deviceReport struct {
	logical  map[string]*logicalDevice
	physical map[string]*physicalDevice
}

// check tracks the devices it finds, so a temperature that is available only now still has its chart on the first
// collection.
func (c *Collector) check(ctx context.Context) error {
	report, err := c.readDevices(ctx)
	if err != nil {
		return err
	}

	c.trackDevices(report)

	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	report, err := c.readDevices(ctx)
	if err != nil {
		return err
	}

	c.trackDevices(report)
	c.writeMetrics(report)

	return nil
}

// readDevices fails unless both reports list devices. A running arcconf cannot be canceled, so the context is checked
// before each run.
func (c *Collector) readDevices(ctx context.Context) (*deviceReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	logical, err := c.readLogicalDevices()
	if err != nil {
		return nil, fmt.Errorf("read logical devices: %w", err)
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	physical, err := c.readPhysicalDevices()
	if err != nil {
		return nil, fmt.Errorf("read physical devices: %w", err)
	}

	return &deviceReport{
		logical:  logical,
		physical: physical,
	}, nil
}

// fieldValue returns the value of a "Name : value" report line.
func fieldValue(line []byte) string {
	_, value, _ := bytes.Cut(line, []byte(":"))
	return string(bytes.TrimSpace(value))
}
