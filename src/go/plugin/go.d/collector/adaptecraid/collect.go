// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"bytes"
	"context"
	"fmt"
)

type deviceSnapshot struct {
	logical  map[string]*logicalDevice
	physical map[string]*physicalDevice
}

func (c *Collector) collectDevices(ctx context.Context) (deviceSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return deviceSnapshot{}, err
	}

	ld, err := c.collectLogicalDevices()
	if err != nil {
		return deviceSnapshot{}, fmt.Errorf("arcconf logical devices: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return deviceSnapshot{}, err
	}

	pd, err := c.collectPhysicalDevices()
	if err != nil {
		return deviceSnapshot{}, fmt.Errorf("arcconf physical devices: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return deviceSnapshot{}, err
	}

	devices := deviceSnapshot{
		logical:  ld,
		physical: pd,
	}
	c.rememberDevices(devices)
	return devices, nil
}

func getColonSepValue(line []byte) string {
	_, after, _ := bytes.Cut(line, []byte(":"))
	return string(bytes.TrimSpace(after))
}
