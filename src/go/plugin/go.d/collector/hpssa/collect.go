// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"context"
	"fmt"
)

// Detection and collection use the same inventory. Only a successful report can retire hardware.
func (c *Collector) poll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := c.exec.controllersInfo()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("query ssacli controllers: %w", err)
	}

	controllers, err := parseSsacliControllersInfo(data)
	if err != nil {
		return fmt.Errorf("parse ssacli controller report: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for slot, controller := range controllers {
		c.metrics.trackController(controller, c.controllers[slot])
	}
	c.controllers = controllers
	return nil
}
