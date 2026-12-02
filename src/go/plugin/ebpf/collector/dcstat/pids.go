// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
)

type pidOutput interface {
	Publish([]pidshm.DCStatRow) error
	Invalidate()
	Close()
}

type pidProcess struct {
	// Ingestion and collection share the counters and cutoff under pidTracker.mu.
	events pidshm.DCStatCounters
	cutoff uint64

	// Only the collection goroutine updates the verified identity and baseline.
	known     bool
	start     uint64
	published bool
	previous  pidshm.DCStatCounters
}

type pidObservation struct {
	pid      uint32
	process  *pidProcess
	events   pidshm.DCStatCounters
	task     taskidentity.Stat
	included bool
}

func (o *pidObservation) live() bool {
	return o.task.Present && o.task.Err == nil && !o.task.ProcessGone()
}

type pidTracker struct {
	mu        sync.Mutex
	processes map[uint32]*pidProcess

	observed []pidObservation
	rows     []pidshm.DCStatRow
	task     func(uint32, uint32) taskidentity.Stat
	now      func() (uint64, error)

	output pidOutput
	closed atomic.Bool
}

func newPIDTracker(output pidOutput) *pidTracker {
	return &pidTracker{
		processes: make(map[uint32]*pidProcess),
		task:      taskidentity.Read,
		now:       taskidentity.PublicationTime,
		output:    output,
	}
}

func (p *pidTracker) consume(events []native.PIDEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, event := range events {
		if event.TGID == 0 || event.Time == 0 || event.Action > native.PIDSlowMiss {
			continue
		}
		process := p.processes[event.TGID]
		if process == nil {
			if len(p.processes) == pidshm.MaxRows {
				continue
			}
			process = &pidProcess{}
			p.processes[event.TGID] = process
		}
		if event.Time <= process.cutoff {
			continue
		}
		switch event.Action {
		case native.PIDReference:
			process.events.Reference++
		case native.PIDSlow:
			process.events.Slow++
		case native.PIDSlowMiss:
			process.events.Slow++
			process.events.Miss++
		}
	}
}

func (p *pidTracker) collect(ctx context.Context) error {
	if p.closed.Load() {
		return nil
	}
	p.snapshot()
	var scanErr error
	var baselines []*pidObservation
	for i := range p.observed {
		if err := ctx.Err(); err != nil {
			return err
		}
		observed := &p.observed[i]
		observed.task = p.task(observed.pid, observed.pid)
		if observed.task.ProcessGone() {
			p.mu.Lock()
			delete(p.processes, observed.pid)
			p.mu.Unlock()
		} else if observed.live() {
			if observed.process.known && observed.process.start != observed.task.Start {
				// Retire an observed replaced identity even if the clock fails.
				p.mu.Lock()
				*observed.process = pidProcess{}
				p.mu.Unlock()
			}
			if !observed.process.known {
				baselines = append(baselines, observed)
			}
		}
		if scanErr == nil {
			scanErr = observed.task.Err
		}
	}
	var stamp uint64
	if len(p.observed) > 0 {
		var err error
		stamp, err = p.stampBaselines(baselines)
		if err != nil {
			p.output.Invalidate()
			return fmt.Errorf("stamp directory cache PID snapshot: %w", err)
		}
	}
	p.prepareRows(stamp)
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.closed.Load() {
		return nil
	}
	if err := p.output.Publish(p.rows); err != nil {
		if p.closed.Load() {
			return nil
		}
		return fmt.Errorf("publish PID snapshot: %w", err)
	}
	for i := range p.observed {
		observed := &p.observed[i]
		if observed.included {
			observed.process.previous = observed.events
			observed.process.published = true
		}
	}
	return scanErr
}

func (p *pidTracker) snapshot() {
	clear(p.observed)
	p.observed = p.observed[:0]
	p.mu.Lock()
	defer p.mu.Unlock()
	for pid, process := range p.processes {
		p.observed = append(p.observed, pidObservation{pid: pid, process: process, events: process.events})
	}
}

func (p *pidTracker) stampBaselines(baselines []*pidObservation) (uint64, error) {
	if len(baselines) == 0 {
		return p.now()
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	stamp, err := p.now()
	if err != nil {
		return 0, err
	}
	// The clock and resets share the ingestion lock so post-cutoff events
	// are counted toward the next snapshot, even during baseline creation.
	for _, observed := range baselines {
		*observed.process = pidProcess{known: true, start: observed.task.Start, cutoff: stamp}
		observed.events = pidshm.DCStatCounters{}
	}
	return stamp, nil
}

func (p *pidTracker) prepareRows(stamp uint64) {
	clear(p.rows)
	p.rows = p.rows[:0]
	for i := range p.observed {
		observed := &p.observed[i]
		process, task := observed.process, observed.task
		if !observed.live() {
			continue
		}
		if process.published && observed.events == process.previous {
			continue
		}
		observed.included = true
		p.rows = append(p.rows, pidshm.DCStatRow{
			PID:      observed.pid,
			Start:    task.Start,
			Comm:     task.Comm,
			CT:       stamp,
			Current:  observed.events,
			Previous: process.previous,
		})
	}
	slices.SortFunc(p.rows, func(a, b pidshm.DCStatRow) int { return cmp.Compare(a.PID, b.PID) })
}

func (p *pidTracker) close() {
	if !p.closed.Swap(true) {
		// Revoking this generation also fences any in-flight publication.
		p.output.Close()
	}
}
