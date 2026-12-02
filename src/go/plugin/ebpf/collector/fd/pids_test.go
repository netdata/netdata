// SPDX-License-Identifier: GPL-3.0-or-later

package fd

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/fd"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManagedFDPIDIntervals(t *testing.T) {
	for name, reportErrors := range map[string]bool{"calls": false, "calls and errors": true} {
		t.Run(name, func(t *testing.T) {
			c := New(pidpublish.New())
			c.CollectPIDs = true
			c.ReportErrors = reportErrors
			c.UpdateEvery = 23
			var stamp atomic.Uint64
			c.pidSources = pidtracker.Sources{
				Task: func(pid uint32) taskidentity.Stat {
					assert.EqualValues(t, 7, pid)
					return taskidentity.Stat{Start: 1, Comm: "worker", Present: true}
				},
				PublicationTime: func() (uint64, error) { return stamp.Load(), nil },
				EventTime:       func() (uint64, error) { return stamp.Load(), nil },
			}
			reader := &controlledPIDReader{
				Reader:  ebpftest.NewReader[native.Snapshot](t.Context()),
				batches: make(chan []native.PIDEvent, 1),
				drained: make(chan struct{}),
			}
			c.open = func(pids bool) (native.Reader, error) {
				assert.True(t, pids)
				return reader, nil
			}
			output := &testPIDOutput{rows: make(chan []pidshm.FDRow, 1)}
			c.startPIDs = func(updateEvery int, showErrors bool) (pidOutput, error) {
				assert.Equal(t, 23, updateEvery)
				assert.Equal(t, reportErrors, showErrors)
				return output, nil
			}
			job := ebpftest.NewJob[native.Snapshot](t, "fd", c, c.UpdateEvery)
			job.Start()
			ebpftest.Receive(t, job.Run.StartupDone())
			require.NoError(t, job.Run.StartupErr())

			reader.batches <- []native.PIDEvent{{TGID: 7, Time: 9, Action: native.PIDOpen, Error: true}}
			ebpftest.Receive(t, reader.drained)
			stamp.Store(10)
			global := native.Snapshot{Open: 20, OpenErrors: 6, Close: 15, CloseErrors: 3}
			wire := job.Collect(reader.Reader, readResult{Snapshot: global})
			callsID := assertChartDefinition(t, wire, callsContext, "Open and close calls", 2195, c.UpdateEvery)
			var errorsID string
			if reportErrors {
				errorsID = assertChartDefinition(t, wire, errorsContext, "Failed open and close calls", 2196, c.UpdateEvery)
			}
			assertSnapshot(t, wire, callsID, errorsID, global)
			assert.Equal(t, []pidshm.FDRow{{PID: 7, Start: 1, Comm: "worker", CT: 10}}, ebpftest.Receive(t, output.rows))

			reader.batches <- []native.PIDEvent{
				{TGID: 7, Time: 10, Action: native.PIDOpen}, // queued at the baseline cutoff
				{TGID: 7, Time: 11, Action: native.PIDOpen},
				{TGID: 7, Time: 12, Action: native.PIDOpen, Error: true},
				{TGID: 7, Time: 13, Action: native.PIDClose, Error: true},
			}
			ebpftest.Receive(t, reader.drained)
			stamp.Store(20)
			wire = job.Collect(reader.Reader, readResult{Err: errors.New("global counter read failed")})
			assert.Contains(t, wire, "SET 'failed' = 1")
			want := pidshm.FDRow{PID: 7, Start: 1, Comm: "worker", CT: 20, Open: 2, Close: 1}
			if reportErrors {
				want.OpenErrors, want.CloseErrors = 1, 1
			}
			assert.Equal(t, []pidshm.FDRow{want}, ebpftest.Receive(t, output.rows))

			stamp.Store(30)
			job.Collect(reader.Reader, readResult{Snapshot: global})
			assert.Empty(t, ebpftest.Receive(t, output.rows), "idle processes do not refresh their clock")

			reader.batches <- []native.PIDEvent{{TGID: 7, Time: 31, Action: native.PIDClose}}
			ebpftest.Receive(t, reader.drained)
			stamp.Store(40)
			job.Collect(reader.Reader, readResult{Snapshot: global})
			assert.Equal(t, []pidshm.FDRow{{PID: 7, Start: 1, Comm: "worker", CT: 40, Close: 1}}, ebpftest.Receive(t, output.rows))

			job.Cleanup()
			assert.EqualValues(t, 1, output.closed.Load())
			assert.EqualValues(t, 1, reader.CloseCount())
			assert.Nil(t, job.Run.Failure())
		})
	}
}

func TestPIDRowCapsV6IntervalCounts(t *testing.T) {
	row := fdRow(pidtracker.Row[pidCounters]{
		Current:  pidCounters{open: 2*math.MaxUint32 + 3, openErrors: math.MaxUint32 + 3, close: 12, closeErrors: 8},
		Previous: pidCounters{open: math.MaxUint32 + 2, openErrors: 3, close: 10, closeErrors: 8},
	})
	assert.Equal(t, pidshm.FDRow{Open: math.MaxUint32, OpenErrors: math.MaxUint32, Close: 2}, row)
}

type controlledPIDReader struct {
	*ebpftest.Reader[native.Snapshot]
	batches chan []native.PIDEvent
	drained chan struct{}
}

func (r *controlledPIDReader) RunPIDs(ctx context.Context, consume func([]native.PIDEvent)) error {
	for {
		select {
		case batch := <-r.batches:
			consume(batch)
			select {
			case r.drained <- struct{}{}:
			case <-ctx.Done():
				return ctx.Err()
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type testPIDOutput struct {
	rows   chan []pidshm.FDRow
	closed atomic.Int32
}

func (o *testPIDOutput) BeginScan() func() { return func() {} }

func (o *testPIDOutput) Publish(rows []pidshm.FDRow) error {
	o.rows <- slices.Clone(rows)
	return nil
}
func (o *testPIDOutput) Invalidate() {}
func (o *testPIDOutput) Close()      { o.closed.Add(1) }
