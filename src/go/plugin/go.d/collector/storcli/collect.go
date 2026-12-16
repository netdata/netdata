// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"context"
	"fmt"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.poll(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	report, err := c.poll(ctx)
	if err != nil {
		return err
	}
	c.writeMetrics(report)
	return nil
}

// poll queries StorCLI and starts tracking the hardware it reports for the first time.
func (c *Collector) poll(ctx context.Context) (*raidReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	controllers, err := c.queryControllers(ctx)
	if err != nil {
		return nil, err
	}

	report := newRAIDReport(controllers)
	switch report.driver {
	case driverMegaRAID:
		if len(controllers[0].PhysicalDrives) > 0 {
			if report.drives, err = c.queryDrives(ctx); err != nil {
				return nil, err
			}
		}
	case driverSAS:
		// The drives of these controllers are not monitored.
	default:
		return nil, fmt.Errorf(
			"unsupported controller driver %q, expected %s or %s", report.driver, driverMegaRAID, driverSAS,
		)
	}
	c.Debugf("found %d controllers, %d physical drives", len(report.controllers), len(report.drives))

	c.trackHardware(report)
	return report, nil
}

func (c *Collector) queryControllers(ctx context.Context) ([]*controllerInfo, error) {
	output, err := c.cli.showControllers()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("query controllers: %w", err)
	}
	controllers, err := parseControllers(output)
	if err != nil {
		return nil, fmt.Errorf("query controllers: %w", err)
	}
	return controllers, nil
}

func (c *Collector) queryDrives(ctx context.Context) (map[driveID]*driveInfo, error) {
	output, err := c.cli.showDrives()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("query physical drives: %w", err)
	}
	drives, err := parseDrives(output)
	if err != nil {
		return nil, fmt.Errorf("query physical drives: %w", err)
	}
	return drives, nil
}
