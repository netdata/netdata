// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"context"
	"encoding/json"
	"fmt"
)

type statsResponse struct {
	Workers []workerStats `json:"workers"`
}

type workerStats struct {
	ID            int    `json:"id"`
	Accepting     int64  `json:"accepting"`
	Requests      int64  `json:"requests"`
	DeltaRequests int64  `json:"delta_requests"`
	Exceptions    int64  `json:"exceptions"`
	HarakiriCount int64  `json:"harakiri_count"`
	Status        string `json:"status"`
	RSS           int64  `json:"rss"`
	VSZ           int64  `json:"vsz"`
	RespawnCount  int64  `json:"respawn_count"`
	TX            int64  `json:"tx"`
	AvgRT         int64  `json:"avg_rt"`
}

func (c *Collector) fetchWorkers(ctx context.Context) ([]workerStats, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	stats, err := c.conn.queryStats()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("failed to query stats: %w", err)
	}

	var resp statsResponse
	if err := json.Unmarshal(stats, &resp); err != nil {
		return nil, fmt.Errorf("failed to decode stats response: %w", err)
	}
	// A stats server with no workers sends an empty array.
	if resp.Workers == nil {
		return nil, fmt.Errorf("unexpected stats response: no workers found")
	}
	return resp.Workers, nil
}
