// SPDX-License-Identifier: GPL-3.0-or-later

package intelgpu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

type gpuSummaryStats struct {
	Frequency struct {
		Actual float64 `json:"actual"`
	} `json:"frequency"`
	Power struct {
		GPU     float64 `json:"gpu"`
		Package float64 `json:"package"`
	} `json:"power"`
	Engines map[string]struct {
		Busy float64 `json:"busy"`
	} `json:"engines"`
}

func (c *Collector) readSample(ctx context.Context) (*gpuSummaryStats, error) {
	bs, err := c.exec.queryGPUSummaryJson()
	if err != nil {
		return nil, err
	}
	if len(bs) == 0 {
		return nil, errors.New("query returned empty response")
	}

	var stats gpuSummaryStats
	if err := json.Unmarshal(bs, &stats); err != nil {
		return nil, fmt.Errorf("decode intel_gpu_top sample: %w", err)
	}
	if len(stats.Engines) == 0 {
		return nil, errors.New("query returned unexpected response")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// An engine detected by Check can be missing from the first scheduled sample.
	c.metrics.discoverEngines(&stats)
	return &stats, nil
}
