// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
)

func (c *Collector) collectOutcomes(ctx context.Context) error {
	if c.outcomes == nil {
		return errors.New("TCP outcome probes are not attached")
	}
	counts, err := c.outcomes.Snapshot()
	if err != nil {
		c.outcomeView.clear()
		return fmt.Errorf("read TCP outcome counters: %w", err)
	}
	view, detailErr := c.outcomes.Recent()
	if err := ctx.Err(); err != nil {
		c.outcomeView.clear()
		return err
	}
	c.outcomeMetrics.observe(counts)
	if detailErr != nil || view == nil {
		c.outcomeView.clear()
		if detailErr != nil {
			c.Limit("socket-tcp-failures", 1, time.Minute).Warningf("collect recent TCP failures: %v", detailErr)
		}
		return nil
	}
	sample := *view
	// Permit a one-second scheduler tick for the next poll. Retention can
	// expire sooner when the sample is close to a rotation boundary.
	if until := sample.Through.Add((time.Duration(c.UpdateEvery) + 1) * time.Second); until.Before(sample.Expires) {
		sample.Expires = until
	}
	c.outcomeView.publish(c.chartRun, &sample)
	return nil
}

type outcomeMetrics struct {
	started         metrix.SnapshotCounter
	established     metrix.SnapshotCounter
	refused         metrix.SnapshotCounter
	timedOut        metrix.SnapshotCounter
	unreachable     metrix.SnapshotCounter
	localError      metrix.SnapshotCounter
	closedPending   metrix.SnapshotCounter
	otherError      metrix.SnapshotCounter
	unknownOutcomes metrix.SnapshotCounter
	omittedDetails  metrix.SnapshotCounter
}

func newOutcomeMetrics(meter metrix.SnapshotMeter) outcomeMetrics {
	return outcomeMetrics{
		started:         meter.Counter("tcp_connect_started"),
		established:     meter.Counter("tcp_connect_established"),
		refused:         meter.Counter("tcp_connect_refused"),
		timedOut:        meter.Counter("tcp_connect_timed_out"),
		unreachable:     meter.Counter("tcp_connect_unreachable"),
		localError:      meter.Counter("tcp_connect_local_error"),
		closedPending:   meter.Counter("tcp_connect_closed_pending"),
		otherError:      meter.Counter("tcp_connect_other_error"),
		unknownOutcomes: meter.Counter("tcp_connect_unknown_outcomes"),
		omittedDetails:  meter.Counter("tcp_connect_omitted_details"),
	}
}

func (m outcomeMetrics) observe(s tcpoutcome.Counters) {
	m.started.ObserveTotal(metrix.SampleValue(s.Started))
	m.established.ObserveTotal(metrix.SampleValue(s.Established))
	m.refused.ObserveTotal(metrix.SampleValue(s.Refused))
	m.timedOut.ObserveTotal(metrix.SampleValue(s.TimedOut))
	m.unreachable.ObserveTotal(metrix.SampleValue(s.Unreachable))
	m.localError.ObserveTotal(metrix.SampleValue(s.LocalError))
	m.closedPending.ObserveTotal(metrix.SampleValue(s.ClosedPending))
	m.otherError.ObserveTotal(metrix.SampleValue(s.OtherError))
	m.unknownOutcomes.ObserveTotal(metrix.SampleValue(s.UnknownOutcomes))
	m.omittedDetails.ObserveTotal(metrix.SampleValue(s.OmittedDetails))
}
