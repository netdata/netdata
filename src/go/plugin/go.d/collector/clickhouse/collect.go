// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"fmt"
)

// collect reads all system tables. A failure of one of them fails the poll.
func (c *Collector) collect(ctx context.Context) (*snapshot, error) {
	s := &snapshot{}
	for _, table := range []struct {
		name string
		read func(context.Context, *snapshot) error
	}{
		{"system.events", c.readEvents},
		{"system.metrics", c.readMetrics},
		{"system.asynchronous_metrics", c.readAsyncMetrics},
		{"system.parts", c.readParts},
		{"system.disks", c.readDisks},
		{"system.processes", c.readProcesses},
	} {
		if err := table.read(ctx, s); err != nil {
			return nil, fmt.Errorf("%s: %w", table.name, err)
		}
	}
	return s, nil
}
