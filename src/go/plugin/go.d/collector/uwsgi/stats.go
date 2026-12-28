// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// statsReply has the part of a Stats Server reply that the collector uses.
// https://github.com/unbit/uwsgi/blob/2.0.30/core/master_utils.c#L794
type statsReply struct {
	Workers []workerStats `json:"workers"`
}

type workerStats struct {
	ID            int    `json:"id"`
	Accepting     int64  `json:"accepting"`
	Requests      int64  `json:"requests"`
	DeltaRequests int64  `json:"delta_requests"` // since the last start of the worker
	Exceptions    int64  `json:"exceptions"`
	HarakiriCount int64  `json:"harakiri_count"`
	Status        string `json:"status"`
	RSS           int64  `json:"rss"`
	VSZ           int64  `json:"vsz"`
	RespawnCount  int64  `json:"respawn_count"`
	TX            int64  `json:"tx"`
	AvgRT         int64  `json:"avg_rt"` // in microseconds
}

func parseWorkers(reply []byte) ([]workerStats, error) {
	var stats statsReply
	if err := json.Unmarshal(reply, &stats); err != nil {
		return nil, fmt.Errorf("decode the uWSGI statistics: %w", err)
	}
	// uWSGI without workers sends an empty list. Other servers, such as the one of the Emperor, send no list.
	if stats.Workers == nil {
		return nil, errors.New("the uWSGI statistics have no list of workers")
	}

	for i := range stats.Workers {
		// uWSGI lists the workers in the order of their IDs, but reports 0 until it starts a worker for the first time.
		if stats.Workers[i].ID == 0 {
			stats.Workers[i].ID = i + 1
		}
	}

	return stats.Workers, nil
}

// statusName returns the status without the signal number, which uWSGI adds while a worker handles a signal ("sig17").
func (w *workerStats) statusName() string {
	if strings.HasPrefix(w.Status, "sig") {
		return "sig"
	}
	return w.Status
}
