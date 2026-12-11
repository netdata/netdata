// SPDX-License-Identifier: GPL-3.0-or-later

package pidtracker

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
)

type mapBaseline[C comparable] struct {
	start     uint64
	origin    C // First counters read after verifying this identity.
	previous  C // Last counters successfully published for this identity.
	published bool
}

type mapObservation[C comparable] struct {
	pid     uint32
	start   uint64
	comm    string
	current C
}

// MapRows selects which verified processes contribute to a published snapshot.
type MapRows uint8

const (
	ChangedMapRows  MapRows = iota // Publish new identities and changed counters.
	AllMapRows                     // Keep idle processes in cumulative group totals.
	WindowedMapRows                // Publish changes over a common interval, resetting unverifiable identities.
)

type mapTracker[C comparable, R any] struct {
	rowPolicy  MapRows
	lastSample time.Time // Start of the last successfully published windowed scan.
	reader     pidmap.Source[C]
	output     Output[R]
	sources    Sources
	row        func(Row[C], C) R
	baselines  map[uint32]mapBaseline[C]
	pending    []mapObservation[C]
	rows       []R
}

// NewMap passes absolute map counters and the verified identity's origin to row.
// Each module converts those counters to its v6 wire representation.
// The managed job serializes collection and cleanup.
func NewMap[C comparable, R any](
	reader pidmap.Source[C], output Output[R], sources Sources, row func(Row[C], C) R, rowPolicy MapRows,
) Collection {
	return &mapTracker[C, R]{
		reader: reader, output: output, sources: sources.withDefaults(),
		row: row, rowPolicy: rowPolicy, baselines: make(map[uint32]mapBaseline[C]),
	}
}

func (p *mapTracker[C, R]) Close() { p.output.Close() }

func (p *mapTracker[C, R]) Collect(ctx context.Context) error {
	finish := p.output.BeginScan()
	defer finish()
	var sampledAt time.Time
	var window time.Duration
	if p.rowPolicy == WindowedMapRows {
		sampledAt = time.Now()
		if !p.lastSample.IsZero() {
			window = sampledAt.Sub(p.lastSample)
		}
	}
	samples, err := p.reader.ReadPIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.output.Invalidate()
		}
		return fmt.Errorf("read PID map: %w", err)
	}

	clear(p.pending)
	p.pending = p.pending[:0]
	var scanErr error
	for _, sample := range samples {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.observe(sample); err != nil && scanErr == nil {
			scanErr = err
		}
	}
	clear(p.rows)
	p.rows = p.rows[:0]
	if len(p.pending) > 0 {
		stamp, err := p.sources.PublicationTime()
		if err != nil {
			p.output.Invalidate()
			return fmt.Errorf("stamp PID snapshot: %w", err)
		}
		slices.SortFunc(p.pending, func(a, b mapObservation[C]) int { return cmp.Compare(a.pid, b.pid) })
		for _, obs := range p.pending {
			base := p.baselines[obs.pid]
			p.rows = append(p.rows, p.row(Row[C]{
				PID: obs.pid, Start: obs.start, Comm: obs.comm, CT: stamp,
				Current: obs.current, Previous: base.previous, Window: window,
			}, base.origin))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.output.Publish(p.rows); err != nil {
		return fmt.Errorf("publish PID snapshot: %w", err)
	}
	if p.rowPolicy == WindowedMapRows {
		p.lastSample = sampledAt
	}
	for _, obs := range p.pending {
		if base, ok := p.baselines[obs.pid]; ok {
			base.previous = obs.current
			base.published = true
			p.baselines[obs.pid] = base
		}
	}
	return scanErr
}

func (p *mapTracker[C, R]) observe(sample pidmap.Sample[C]) error {
	pid := sample.PID
	task := p.sources.Task(pid)
	if task.ProcessGone() {
		delete(p.baselines, pid)
		return p.reader.DeletePID(pid)
	}
	if task.Err != nil || !task.Present {
		if p.rowPolicy == WindowedMapRows {
			delete(p.baselines, pid)
		}
		return task.Err
	}
	obs := mapObservation[C]{pid: pid, start: task.Start, comm: task.Comm}
	base, known := p.baselines[pid]
	// An unpublished origin may fall between two successful group samples.
	if !known || base.start != task.Start || (p.rowPolicy == WindowedMapRows && !base.published) {
		// The old process could have incremented the map between traversal
		// and identity verification. Start the new identity after both.
		origin, err := p.reader.ReadPID(pid)
		if err != nil {
			delete(p.baselines, pid)
			// A zero-delta identity observation still fences stale peer rows.
			p.pending = append(p.pending, obs)
			return fmt.Errorf("read PID %d baseline: %w", pid, err)
		}
		p.baselines[pid] = mapBaseline[C]{start: task.Start, origin: origin, previous: origin}
		obs.current = origin
	} else {
		if p.rowPolicy != AllMapRows && base.published && base.previous == sample.Counters {
			return nil
		}
		obs.current = sample.Counters
	}
	p.pending = append(p.pending, obs)
	return nil
}
