// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"context"
	"errors"
	"fmt"
)

// check tracks the GPUs it finds, so a reading that is available only now still has its chart on the first collection.
func (c *Collector) check(ctx context.Context) error {
	if err := c.smi.start(ctx); err != nil {
		return err
	}

	listed, err := c.queryGPUs(ctx)
	if err != nil {
		return err
	}

	c.trackGPUs(listed)
	if len(c.gpus) == 0 {
		return errors.New("nvidia-smi lists no GPUs")
	}

	return nil
}

// collect succeeds without GPUs, so the charts of the last GPU are removed when it leaves the listing.
func (c *Collector) collect(ctx context.Context) error {
	listed, err := c.queryGPUs(ctx)
	if err != nil {
		return err
	}

	c.trackGPUs(listed)
	for i := range listed {
		if gpu, ok := c.gpus[listed[i].UUID]; ok {
			c.mx.writeGPU(gpu, &listed[i])
		}
	}

	return nil
}

func (c *Collector) queryGPUs(ctx context.Context) ([]gpuInfo, error) {
	data, err := c.smi.query(ctx)
	if err != nil {
		return nil, fmt.Errorf("query nvidia-smi: %w", err)
	}

	gpus, err := parseGPUs(data)
	if err != nil {
		return nil, fmt.Errorf("decode nvidia-smi XML: %w", err)
	}

	return gpus, nil
}
