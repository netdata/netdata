// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"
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
	report, err := c.queryControllers(ctx)
	if err != nil {
		return nil, err
	}
	if report.hasDrives() {
		if report.drives, err = c.queryDrives(ctx, report); err != nil {
			return nil, err
		}
	}
	c.Debugf("found %d controllers, %d physical drives", len(report.controllers), len(report.drives))

	c.trackHardware(report)
	return report, nil
}

func (c *Collector) queryControllers(ctx context.Context) (*raidReport, error) {
	replies, err := runQuery[controllerInfo](ctx, c.cli.showControllers)
	if err == nil {
		err = errIfAllFailed(replies)
	}
	if err != nil {
		return nil, fmt.Errorf("query controllers: %w", err)
	}
	for _, reply := range replies {
		number := reply.CommandStatus.ControllerNumber
		if err := reply.CommandStatus.err(); err != nil {
			c.Limit(fmt.Sprintf("storcli:controller:%d", number), 1, time.Hour).
				Warningf("query controllers: controller %d: %v", number, err)
		}
	}
	return newRAIDReport(replies)
}

func (c *Collector) queryDrives(ctx context.Context, report *raidReport) (map[driveID]*driveInfo, error) {
	replies, err := runQuery[jsonSections](ctx, c.cli.showDrives)
	if err != nil {
		return nil, fmt.Errorf("query physical drives: %w", err)
	}
	for _, reply := range replies {
		number := reply.CommandStatus.ControllerNumber
		// A controller without drives or enclosures also replies with a failure.
		controller := report.controllers[number]
		if err := reply.CommandStatus.err(); err != nil && controller != nil && controller.hasDrives() {
			c.Limit(fmt.Sprintf("storcli:drives:%d", number), 1, time.Hour).
				Warningf("query physical drives: controller %d: %v", number, err)
		}
	}
	drives, err := parseDrives(replies)
	if err != nil {
		return nil, fmt.Errorf("query physical drives: %w", err)
	}
	return drives, nil
}

// runQuery returns the replies of all controllers, at least one. Some of them, or all, can be failures.
func runQuery[T any](ctx context.Context, query func() ([]byte, error)) ([]controllerReply[T], error) {
	output, queryErr := query()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// StorCLI can exit with an error if one controller has nothing to report, such as an HBA without enclosures. The
	// output is still complete, and its replies tell which controllers failed.
	_, exited := errors.AsType[*exec.ExitError](queryErr)
	if queryErr != nil && !exited {
		return nil, queryErr
	}
	replies, err := parseReplies[T](output)
	if err != nil && queryErr != nil {
		return nil, queryErr
	}
	return replies, err
}
