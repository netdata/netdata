// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"
	"errors"
	"math"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSocketCollectPIDs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.CollectPIDs, c.UpdateEvery = true, 2
		reader := &pidReader{samples: make(chan pidRead, 1)}
		defer close(reader.samples)
		sample := pidRead{counts: native.PIDSnapshot{BytesSent: 500, TCPSent: 5}}
		reader.samples <- sample
		output := &pidTestOutput{}
		c.open = func(pids bool) (native.Reader, error) {
			assert.True(t, pids)
			return reader, nil
		}
		c.startPIDs = func(interval int) (pidOutput, error) {
			assert.Equal(t, 2, interval)
			return output, nil
		}
		c.pidSources = pidtracker.Sources{
			Task: func(pid uint32) taskidentity.Stat {
				assert.EqualValues(t, 23, pid)
				return taskidentity.Stat{Start: 10, Comm: "worker", Present: true}
			},
			PublicationTime: func() (uint64, error) { return 100, nil },
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.Run(ctx, func() {}) }()
		synctest.Wait()
		baseline := pidshm.SocketRow{PID: 23, Start: 10, Comm: "worker", CT: 100, WindowSeconds: 2}
		require.Equal(t, []pidshm.SocketRow{baseline}, output.rows)

		sample.hostErr = errors.New("host map unavailable")
		sample.counts = native.PIDSnapshot{
			BytesSent: 535, BytesReceived: 60, TCPSent: 7, TCPReceived: 5,
			UDPSent: 7, UDPReceived: 9, TCPClose: 2, TCPConnectIPv4: 1, TCPConnectIPv6: 3,
		}
		reader.samples <- sample
		time.Sleep(2 * time.Second)
		synctest.Wait()
		_, window, _ := c.LatestSample()
		assert.Zero(t, window)
		want := pidshm.SocketRow{
			PID: 23, Start: 10, Comm: "worker", CT: 100, WindowSeconds: 2,
			BytesSent: 35, BytesReceived: 60, TCPSent: 2, TCPReceived: 5,
			UDPSent: 7, UDPReceived: 9, TCPClose: 2, TCPConnectIPv4: 1, TCPConnectIPv6: 3,
		}
		require.Equal(t, []pidshm.SocketRow{want}, output.rows)

		sample.pidErr = errors.New("PID map unavailable")
		sample.hostErr, sample.host.TCPSent = nil, 12
		reader.samples <- sample
		time.Sleep(2 * time.Second)
		synctest.Wait()
		host, window, _ := c.LatestSample()
		assert.Equal(t, 4*time.Second, window)
		assert.EqualValues(t, 12, host.TCPSent)
		assert.Equal(t, 1, output.invalidations)
		sample.pidErr = nil
		sample.counts.BytesSent += 40
		reader.samples <- sample
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.Len(t, output.rows, 1)
		assert.EqualValues(t, 40, output.rows[0].BytesSent)
		assert.EqualValues(t, 4, output.rows[0].WindowSeconds)

		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, 1, output.closes)
		assert.Equal(t, 1, reader.closes)
	})
}

func TestSocketPIDRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := New(pidpublish.New())
		c.UpdateEvery = 2
		output := &pidTestOutput{}
		c.startPIDs = func(int) (pidOutput, error) { return output, nil }
		var unverifiable uint32
		c.pidSources.Task = func(pid uint32) taskidentity.Stat {
			if pid == unverifiable {
				return taskidentity.Stat{Err: errors.New("proc stat unavailable")}
			}
			return taskidentity.Stat{Start: uint64(pid), Present: true}
		}
		c.pidSources.PublicationTime = func() (uint64, error) { return 100, nil }
		reader := &pidReader{}
		tracker, err := c.openPIDTracker(reader)
		require.NoError(t, err)
		defer tracker.Close()
		collect := func(proc23, proc24 uint64) error {
			time.Sleep(2 * time.Second)
			reader.counts.BytesSent = proc23
			reader.extra = []pidmap.Sample[native.PIDSnapshot]{{PID: 24, Counters: native.PIDSnapshot{BytesSent: proc24}}}
			return tracker.Collect(t.Context())
		}
		check := func(want ...pidshm.SocketRow) {
			t.Helper()
			for i := range want {
				want[i].CT = 100
				want[i].Start = uint64(want[i].PID)
			}
			require.Equal(t, want, output.rows)
		}
		require.NoError(t, collect(10, 20))
		unverifiable = 23
		require.ErrorContains(t, collect(20, 30), "proc stat")
		check(pidshm.SocketRow{PID: 24, WindowSeconds: 2, BytesSent: 10})

		unverifiable = 0
		output.err = errors.New("write failed")
		require.ErrorIs(t, collect(30, 40), output.err)
		output.err = nil
		require.NoError(t, collect(40, 50))
		check(pidshm.SocketRow{PID: 23, WindowSeconds: 4}, pidshm.SocketRow{PID: 24, WindowSeconds: 4, BytesSent: 20})
		require.NoError(t, collect(45, 55))
		check(pidshm.SocketRow{PID: 23, WindowSeconds: 2, BytesSent: 5}, pidshm.SocketRow{PID: 24, WindowSeconds: 2, BytesSent: 5})
		require.NoError(t, collect(45, 55))
		require.Empty(t, output.rows)
		require.NoError(t, collect(65, 55))
		check(pidshm.SocketRow{PID: 23, WindowSeconds: 2, BytesSent: 20})
	})
}

func TestSocketLongWindow(t *testing.T) {
	const maxDivisor = math.MaxInt32 / 1000
	row := socketRow(pidtracker.Row[native.PIDSnapshot]{
		Window:  2 * maxDivisor * time.Second,
		Current: native.PIDSnapshot{BytesSent: math.MaxUint64, TCPSent: 4},
	}, 2)
	assert.EqualValues(t, maxDivisor, row.WindowSeconds)
	assert.Equal(t, uint64(math.MaxUint64/2), row.BytesSent)
	assert.EqualValues(t, 2, row.TCPSent)
}

func TestSocketPIDStartup(t *testing.T) {
	for _, tc := range []struct {
		name             string
		cancelAfterStart bool
	}{
		{name: "publication fails"},
		{name: "canceled after starting publication", cancelAfterStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := New(pidpublish.New())
			c.CollectPIDs = true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader := &pidReader{}
			output := &pidTestOutput{}
			startErr := errors.New("publication unavailable")
			c.open = func(bool) (native.Reader, error) { return reader, nil }
			c.startPIDs = func(int) (pidOutput, error) {
				if tc.cancelAfterStart {
					cancel()
					return output, nil
				}
				return nil, startErr
			}
			err := c.Run(ctx, func() { t.Fatal("job announced readiness during failed startup") })
			if tc.cancelAfterStart {
				require.ErrorIs(t, err, context.Canceled)
				assert.Equal(t, 1, output.closes)
			} else {
				require.ErrorIs(t, err, startErr)
				assert.Zero(t, output.closes)
			}
			assert.Equal(t, 1, reader.closes)
		})
	}
}

type pidRead struct {
	host            native.Snapshot
	counts          native.PIDSnapshot
	hostErr, pidErr error
}

type pidReader struct {
	pidRead
	extra   []pidmap.Sample[native.PIDSnapshot]
	samples chan pidRead
	closes  int
}

func (r *pidReader) RefreshTargets() error { return nil }
func (r *pidReader) Read() (native.Snapshot, error) {
	r.pidRead = <-r.samples
	return r.host, r.hostErr
}
func (r *pidReader) Close() { r.closes++ }
func (r *pidReader) ReadPIDs(context.Context) ([]pidmap.Sample[native.PIDSnapshot], error) {
	return append([]pidmap.Sample[native.PIDSnapshot]{{PID: 23, Counters: r.counts}}, r.extra...), r.pidErr
}
func (r *pidReader) ReadPID(pid uint32) (native.PIDSnapshot, error) {
	for _, sample := range r.extra {
		if sample.PID == pid {
			return sample.Counters, nil
		}
	}
	return r.counts, nil
}
func (*pidReader) DeletePID(uint32) error { return nil }

type pidTestOutput struct {
	err                   error
	rows                  []pidshm.SocketRow
	invalidations, closes int
}

func (*pidTestOutput) BeginScan() func() { return func() {} }
func (o *pidTestOutput) Publish(rows []pidshm.SocketRow) error {
	if o.err != nil {
		return o.err
	}
	o.rows = slices.Clone(rows)
	return nil
}
func (o *pidTestOutput) Invalidate() { o.invalidations++ }
func (o *pidTestOutput) Close()      { o.closes++ }
