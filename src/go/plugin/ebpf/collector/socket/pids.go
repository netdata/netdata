// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

type pidOutput = pidtracker.Output[pidshm.SocketRow]

func (c *Collector) runPIDs(ctx context.Context, reader native.Reader, pids pidtracker.Collection) error {
	ticker := time.NewTicker(time.Duration(c.UpdateEvery) * time.Second)
	defer ticker.Stop()
	for {
		if err := reader.RefreshTargets(); err != nil {
			c.Limit("socket-attach", 1, time.Minute).Warningf("refresh socket PID probes: %v", err)
		}
		if err := pids.Collect(ctx); err != nil && ctx.Err() == nil {
			c.Limit("socket-pids", 1, time.Minute).Warningf("collect socket PID counters: %v", err)
		}

		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-ticker.C:
		}
	}
}

func (c *Collector) openPIDTracker(reader native.Reader) (pidtracker.Collection, error) {
	output, err := c.startPIDs(c.UpdateEvery)
	if err != nil {
		return nil, fmt.Errorf("start socket PID publication: %w", err)
	}
	convert := func(row pidtracker.Row[native.PIDSnapshot], _ native.PIDSnapshot) pidshm.SocketRow {
		return socketRow(row, c.UpdateEvery)
	}
	return pidtracker.NewMap(reader, output, c.pidSources, convert, pidtracker.WindowedMapRows), nil
}

func socketRow(row pidtracker.Row[native.PIDSnapshot], updateEvery int) pidshm.SocketRow {
	seconds := uint64(updateEvery) // The first sample contains only zero baselines.
	if row.Window > 0 {
		seconds = uint64(max(1, row.Window.Round(time.Second)/time.Second))
	}
	// The cgroup bandwidth dimension stores 1000 times the divisor in an int32.
	// For longer gaps, express each delta over the largest representable window.
	divisor := min(seconds, uint64(math.MaxInt32/1000))
	delta := func(current, previous uint64) uint64 {
		if current < previous {
			return 0
		}
		n := current - previous
		if divisor == seconds {
			return n
		}
		hi, lo := bits.Mul64(n, divisor)
		scaled, _ := bits.Div64(hi, lo, seconds)
		return scaled
	}
	current, prev := row.Current, row.Previous
	return pidshm.SocketRow{
		PID: row.PID, Start: row.Start, Comm: row.Comm, CT: row.CT, WindowSeconds: uint32(divisor),
		BytesSent:      delta(current.BytesSent, prev.BytesSent),
		BytesReceived:  delta(current.BytesReceived, prev.BytesReceived),
		TCPSent:        delta(current.TCPSent, prev.TCPSent),
		TCPReceived:    delta(current.TCPReceived, prev.TCPReceived),
		UDPSent:        delta(current.UDPSent, prev.UDPSent),
		UDPReceived:    delta(current.UDPReceived, prev.UDPReceived),
		TCPClose:       delta(current.TCPClose, prev.TCPClose),
		TCPConnectIPv4: delta(current.TCPConnectIPv4, prev.TCPConnectIPv4),
		TCPConnectIPv6: delta(current.TCPConnectIPv6, prev.TCPConnectIPv6),
	}
}
