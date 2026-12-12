// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
)

func (c *Collector) collectRetransmissions(ctx context.Context) error {
	if c.retransmissions == nil {
		return errors.New("TCP retransmission probes are not attached")
	}
	// Read tracking loss after the cut so it covers the complete detail window.
	interval, detailErr := c.retransmissions.Recent(ctx)
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(detailErr, tcpretransmit.ErrUnrecoverable) {
		c.invalidateRetransmissions()
		return fmt.Errorf("seal TCP retransmission interval: %w", detailErr)
	}
	counts, err := c.retransmissions.Snapshot()
	if err != nil {
		c.invalidateRetransmissions()
		return fmt.Errorf("read TCP retransmission counters: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.retransmitMetrics.observe(counts)
	if detailErr != nil {
		c.retransmissionView.clear()
		// A failed rotation before the switch leaves the current interval intact.
		if !errors.Is(detailErr, tcpretransmit.ErrBeforeSwitch) {
			c.retransmissionWindow.Reset()
		}
		c.Limit("socket-tcp-retransmission-detail", 1, time.Minute).Warningf("collect recent TCP retransmissions: %v", detailErr)
		return nil
	}
	c.retransmissionView.publish(c.chartRun, c.retransmissionWindow.Add(interval, counts.Untracked, c.UpdateEvery))
	return nil
}

func (c *Collector) invalidateRetransmissions() {
	c.retransmissionView.clear()
	c.retransmissionWindow.Reset()
}

type retransmissionMetrics struct {
	grouped      metrix.SnapshotCounter
	unattributed metrix.SnapshotCounter
	untracked    metrix.SnapshotCounter
}

func newRetransmissionMetrics(meter metrix.SnapshotMeter) retransmissionMetrics {
	return retransmissionMetrics{
		grouped:      meter.Counter("tcp_retransmissions_grouped"),
		unattributed: meter.Counter("tcp_retransmissions_unattributed"),
		untracked:    meter.Counter("tcp_retransmission_untracked"),
	}
}

func (m retransmissionMetrics) observe(s tcpretransmit.Counters) {
	m.grouped.ObserveTotal(metrix.SampleValue(s.Grouped))
	m.unattributed.ObserveTotal(metrix.SampleValue(s.Unattributed))
	m.untracked.ObserveTotal(metrix.SampleValue(s.Untracked))
}
