// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import "context"

func (c *Collector) check(ctx context.Context) error {
	if err := c.top.start(ctx); err != nil {
		return err
	}
	sample, err := c.readSample()
	if err != nil {
		return err
	}

	// An engine seen here can be missing from the first scheduled sample.
	c.trackEngines(sample)

	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	sample, err := c.readSample()
	if err != nil {
		return err
	}

	c.trackEngines(sample)
	c.writeSample(sample)

	return nil
}

func (c *Collector) readSample() (*gpuSample, error) {
	data, err := c.top.latestSample()
	if err != nil {
		return nil, err
	}
	return parseSample(data)
}
