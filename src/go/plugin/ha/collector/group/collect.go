// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

type collectorMetrics struct {
	role  metrix.StateSetInstrument
	epoch metrix.SnapshotGauge
}

func newCollectorMetrics(m metrix.SnapshotMeter) collectorMetrics {
	states := make([]string, 0, len(status.Roles))
	for _, role := range status.Roles {
		states = append(states, string(role))
	}
	return collectorMetrics{
		role: m.StateSet(
			"role_state",
			metrix.WithStateSetStates(states...),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		epoch: m.Gauge("takeover_epoch"),
	}
}

// Collect reports the local member's role and takeover epoch as Run holds them.
func (c *Collector) Collect(context.Context) error {
	local, ok := c.localState()
	if !ok {
		return errors.New("group runtime is not running")
	}
	c.metrics.role.Enable(string(local.Role))
	c.metrics.epoch.Observe(float64(local.Epoch))
	return nil
}
