// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
)

func (c *Collector) collectAcceptOverflows(ctx context.Context) error {
	if c.acceptOverflows == nil {
		return errors.New("TCP accept overflow probes are not attached")
	}
	// Read observation errors after the cut so they cover the complete detail window.
	interval, detailErr := c.acceptOverflows.Recent(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(detailErr, tcpaccept.ErrUnrecoverable) {
		c.invalidateAcceptOverflows()
		return fmt.Errorf("seal TCP accept overflow interval: %w", detailErr)
	}
	counts, err := c.acceptOverflows.Snapshot()
	if err != nil {
		c.invalidateAcceptOverflows()
		return fmt.Errorf("read TCP accept overflow counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.acceptOverflowMetrics.observe(counts)
	if detailErr != nil {
		c.acceptOverflowView.clear()
		// A failed rotation before the switch leaves the current interval intact.
		if !errors.Is(detailErr, tcpaccept.ErrBeforeSwitch) {
			c.acceptOverflowWindow.Reset()
		}
		c.Limit("socket-tcp-accept-overflow-detail", 1, time.Minute).Warningf("collect recent TCP accept overflows: %v", detailErr)
		return nil
	}
	c.acceptOverflowView.publish(c.chartRun, c.acceptOverflowWindow.Add(interval, counts.Errors, c.UpdateEvery))
	return nil
}

func (c *Collector) invalidateAcceptOverflows() {
	c.acceptOverflowView.clear()
	c.acceptOverflowWindow.Reset()
}

type acceptOverflowMetrics struct {
	grouped      metrix.SnapshotCounter
	unattributed metrix.SnapshotCounter
	errors       metrix.SnapshotCounter
}

func newAcceptOverflowMetrics(meter metrix.SnapshotMeter) acceptOverflowMetrics {
	return acceptOverflowMetrics{
		grouped:      meter.Counter("tcp_accept_overflows_grouped"),
		unattributed: meter.Counter("tcp_accept_overflows_unattributed"),
		errors:       meter.Counter("tcp_accept_observation_errors"),
	}
}

func (m acceptOverflowMetrics) observe(s tcpaccept.Counters) {
	m.grouped.ObserveTotal(metrix.SampleValue(s.Grouped))
	m.unattributed.ObserveTotal(metrix.SampleValue(s.Unattributed))
	m.errors.ObserveTotal(metrix.SampleValue(s.Errors))
}
