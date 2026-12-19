// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"context"
	"errors"
	"fmt"
)

// check succeeds when a station reported at least one charted reading. It writes nothing.
func (c *Collector) check(ctx context.Context) error {
	aps, err := c.queryAccessPoints(ctx)
	if err != nil {
		return err
	}
	for _, ap := range aps {
		if ap.stations.hasReadings() {
			return nil
		}
	}
	return errors.New("no stations connected to the access points")
}

func (c *Collector) collect(ctx context.Context) error {
	aps, err := c.queryAccessPoints(ctx)
	if err != nil {
		return err
	}
	// A successful empty station dump still confirms the access point exists: its charts stay, with gaps.
	for _, ap := range aps {
		c.metrics.write(ap)
	}
	return nil
}

// queryAccessPoints lists the interfaces of type AP and reads the stations of each.
func (c *Collector) queryAccessPoints(ctx context.Context) ([]accessPoint, error) {
	output, err := c.iw.listInterfaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("list wireless interfaces: %w", err)
	}

	aps, err := parseIwDev(output)
	if err != nil {
		return nil, fmt.Errorf("parse 'iw dev' output: %w", err)
	}
	if len(aps) == 0 {
		return nil, errors.New("no wireless interfaces of type AP")
	}

	for i := range aps {
		output, err := c.iw.stationDump(ctx, aps[i].device)
		if err != nil {
			return nil, fmt.Errorf("dump stations of %q: %w", aps[i].device, err)
		}
		aps[i].stations = parseStationDump(output)
	}

	return aps, nil
}
