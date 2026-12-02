// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
)

type mapBaseline struct {
	start     uint64
	origin    native.Snapshot
	previous  pidshm.DCStatCounters
	published bool
}

type pidMapTracker struct {
	reader    native.PIDMapReader
	output    pidOutput
	sources   pidtracker.Sources
	baselines map[uint32]mapBaseline
	rows      []pidshm.DCStatRow
}

func newPIDMapTracker(reader native.PIDMapReader, output pidOutput, sources pidtracker.Sources) *pidMapTracker {
	if sources.Task == nil {
		sources.Task = func(pid uint32) taskidentity.Stat { return taskidentity.Read(pid, pid) }
	}
	if sources.PublicationTime == nil {
		sources.PublicationTime = taskidentity.PublicationTime
	}
	return &pidMapTracker{reader: reader, output: output, sources: sources, baselines: make(map[uint32]mapBaseline)}
}

func (p *pidMapTracker) Close() { p.output.Close() }

func (p *pidMapTracker) Collect(ctx context.Context) error {
	finish := p.output.BeginScan()
	defer finish()
	samples, err := p.reader.ReadPIDs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.output.Invalidate()
		}
		return fmt.Errorf("read dcstat PID map: %w", err)
	}

	clear(p.rows)
	p.rows = p.rows[:0]
	var scanErr error
	for _, sample := range samples {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := p.observe(sample); err != nil && scanErr == nil {
			scanErr = err
		}
	}
	if len(p.rows) > 0 {
		stamp, err := p.sources.PublicationTime()
		if err != nil {
			p.output.Invalidate()
			return fmt.Errorf("stamp dcstat PID snapshot: %w", err)
		}
		slices.SortFunc(p.rows, func(a, b pidshm.DCStatRow) int { return cmp.Compare(a.PID, b.PID) })
		for i := range p.rows {
			p.rows[i].CT = stamp
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.output.Publish(p.rows); err != nil {
		return fmt.Errorf("publish dcstat PID snapshot: %w", err)
	}
	for _, row := range p.rows {
		if baseline, ok := p.baselines[row.PID]; ok {
			baseline.previous = row.Current
			baseline.published = true
			p.baselines[row.PID] = baseline
		}
	}
	return scanErr
}

func (p *pidMapTracker) observe(sample native.PIDSnapshot) error {
	pid := sample.PID
	task := p.sources.Task(pid)
	if task.ProcessGone() {
		delete(p.baselines, pid)
		return p.reader.DeletePID(pid)
	}
	if task.Err != nil || !task.Present {
		return task.Err
	}
	row := pidshm.DCStatRow{PID: pid, Start: task.Start, Comm: task.Comm}
	baseline, known := p.baselines[pid]
	if !known || baseline.start != task.Start {
		// The old process could have incremented the map between traversal
		// and identity verification. Start the new identity after both.
		origin, err := p.reader.ReadPID(pid)
		p.rows = append(p.rows, row)
		if err != nil {
			delete(p.baselines, pid)
			return fmt.Errorf("read dcstat PID %d baseline: %w", pid, err)
		}
		p.baselines[pid] = mapBaseline{start: task.Start, origin: origin}
		return nil
	}
	row.Previous = baseline.previous
	row.Current = pidshm.DCStatCounters{
		Reference: sample.Counters.Reference - baseline.origin.Reference,
		Slow:      sample.Counters.Slow - baseline.origin.Slow,
		Miss:      sample.Counters.Miss - baseline.origin.Miss,
	}
	if !baseline.published || row.Current != row.Previous {
		p.rows = append(p.rows, row)
	}
	return nil
}
