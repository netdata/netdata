// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rethinkdb/rethinkdbfunc"
)

// funcDeps gives the Functions the job's connection without exposing the collector to them.
type funcDeps struct {
	collector *Collector
}

func (d funcDeps) Jobs(ctx context.Context) ([]rethinkdbfunc.Job, error) {
	conn := d.collector.currentConn()
	if conn == nil {
		return nil, rethinkdbfunc.ErrNotConnected
	}

	rows, err := conn.readSystemTable(ctx, "jobs")
	if err != nil {
		return nil, err
	}
	jobs := make([]rethinkdbfunc.Job, len(rows))
	for i, row := range rows {
		if err := json.Unmarshal(row, &jobs[i]); err != nil {
			return nil, fmt.Errorf("parse a row of the jobs table: %w", err)
		}
	}
	return jobs, nil
}
