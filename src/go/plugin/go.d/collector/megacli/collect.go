// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"context"
	"errors"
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

// poll queries MegaCLI and starts tracking the hardware it reports for the first time.
func (c *Collector) poll(ctx context.Context) (*raidReport, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	adapters, err := c.queryAdapters(ctx)
	if err != nil {
		return nil, err
	}
	bbus, err := c.queryBBUs(ctx)
	if err != nil {
		return nil, err
	}

	report := newRAIDReport(adapters, bbus)
	c.Debugf("found %d adapters, %d physical drives, %d BBUs", len(adapters), len(report.drives), len(bbus))
	c.trackHardware(report)

	if len(report.adapters) == 0 && !report.hasBBUReadings() {
		return nil, errors.New("MegaCLI reported no physical drives and no BBU readings")
	}
	return report, nil
}

func (c *Collector) queryAdapters(ctx context.Context) (map[string]*adapterInfo, error) {
	output, err := c.cli.listAdapters()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("query adapters and physical drives: %w", err)
	}
	adapters := parseAdapters(output)
	if len(adapters) == 0 {
		return nil, errors.New("MegaCLI reported no adapters")
	}
	return adapters, nil
}

// queryBBUs returns no BBUs when the query fails, and does not repeat a failed query.
// Its only error is a cancelled context.
func (c *Collector) queryBBUs(ctx context.Context) (map[string]*bbuInfo, error) {
	if c.bbuQueryFailed {
		return nil, nil
	}
	output, err := c.cli.listBBUs()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		c.bbuQueryFailed = true
		c.Warningf("BBU query failed, BBUs are not monitored until the job restarts: %v", err)
		return nil, nil
	}
	return parseBBUs(output), nil
}
