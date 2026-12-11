// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidtracker tracks verified process identities and publication baselines for PID events.
package pidtracker

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
)

type Output[R any] interface {
	BeginScan() func()
	Publish([]R) error
	Invalidate()
	Close()
}

type pidProcess[C comparable] struct {
	// Ingestion and collection share the counters and cutoff under Tracker.mu.
	events C
	cutoff uint64

	// Only the collection goroutine updates the verified identity and baseline.
	known     bool
	start     uint64
	published bool
	previous  C
}

type pidObservation[C comparable] struct {
	pid     uint32
	process *pidProcess[C]
	events  C
	task    taskidentity.Stat
}

func (o *pidObservation[C]) live() bool {
	return o.task.Present && o.task.Err == nil && !o.task.ProcessGone()
}

// Sources optionally overrides the live process identity and clock sources.
type Sources struct {
	Task            func(uint32) taskidentity.Stat
	PublicationTime func() (uint64, error)
	EventTime       func() (uint64, error)
}

func (sources Sources) withDefaults() Sources {
	if sources.Task == nil {
		sources.Task = func(pid uint32) taskidentity.Stat { return taskidentity.Read(pid, pid) }
	}
	if sources.PublicationTime == nil {
		sources.PublicationTime = taskidentity.PublicationTime
	}
	if sources.EventTime == nil {
		sources.EventTime = taskidentity.EventTime
	}
	return sources
}

// Collection is owned by a managed job and may use either a map or an event stream.
type Collection interface {
	Collect(context.Context) error
	Close()
}

// Row is a verified process observation with a baseline from the last successful publication.
type Row[C comparable] struct {
	PID      uint32
	Start    uint64
	Comm     string
	CT       uint64
	Current  C
	Previous C
	Window   time.Duration // Elapsed between successful group samples for WindowedMapRows.
}

// Tracker allows one event reader to call Consume concurrently with the collector's
// Collect calls. Close can revoke its output while a collection is still in flight.
type Tracker[C comparable, R any] struct {
	mu        sync.Mutex
	processes map[uint32]*pidProcess[C]

	observed  []pidObservation[C]
	included  []*pidObservation[C]
	rows      []R
	sources   Sources
	maxAction pidring.Action
	count     func(*C, pidring.Event)
	row       func(Row[C]) R

	output Output[R]
	closed atomic.Bool
}

// New tracks events through maxAction. count updates the process totals.
func New[C comparable, R any](
	output Output[R], sources Sources, maxAction pidring.Action, count func(*C, pidring.Event), row func(Row[C]) R,
) *Tracker[C, R] {
	return &Tracker[C, R]{
		processes: make(map[uint32]*pidProcess[C]),
		sources:   sources.withDefaults(),
		maxAction: maxAction,
		count:     count,
		row:       row,
		output:    output,
	}
}

func (p *Tracker[C, R]) Consume(events []pidring.Event) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, event := range events {
		pid := event.TGID
		if pid == 0 || event.Time == 0 || event.Action > p.maxAction {
			continue
		}
		process := p.processes[pid]
		if process == nil {
			if len(p.processes) == pidshm.MaxRows {
				continue
			}
			process = &pidProcess[C]{}
			p.processes[pid] = process
		}
		if event.Time > process.cutoff {
			p.count(&process.events, event)
		}
	}
}

func (p *Tracker[C, R]) Collect(ctx context.Context) error {
	if p.closed.Load() {
		return nil
	}
	finishScan := p.output.BeginScan()
	defer finishScan()
	p.snapshot()
	var scanErr error
	var baselines []*pidObservation[C]
	for i := range p.observed {
		if err := ctx.Err(); err != nil {
			return err
		}
		observed := &p.observed[i]
		observed.task = p.sources.Task(observed.pid)
		if observed.task.ProcessGone() {
			p.mu.Lock()
			delete(p.processes, observed.pid)
			p.mu.Unlock()
		} else if observed.live() {
			if observed.process.known && observed.process.start != observed.task.Start {
				// Retire an observed replaced identity even if the clock fails.
				p.mu.Lock()
				*observed.process = pidProcess[C]{}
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
			return fmt.Errorf("stamp PID snapshot: %w", err)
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
	for _, observed := range p.included {
		observed.process.previous = observed.events
		observed.process.published = true
	}
	return scanErr
}

func (p *Tracker[C, R]) snapshot() {
	clear(p.observed)
	p.observed = p.observed[:0]
	p.mu.Lock()
	defer p.mu.Unlock()
	for pid, process := range p.processes {
		p.observed = append(p.observed, pidObservation[C]{pid: pid, process: process, events: process.events})
	}
}

func (p *Tracker[C, R]) stampBaselines(baselines []*pidObservation[C]) (uint64, error) {
	stamp, err := p.sources.PublicationTime()
	if err != nil {
		return 0, fmt.Errorf("read publication clock: %w", err)
	}
	if len(baselines) == 0 {
		return stamp, nil
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// The event clock and resets share the ingestion lock so post-cutoff
	// events are counted toward the next snapshot.
	cutoff, err := p.sources.EventTime()
	if err != nil {
		return 0, fmt.Errorf("read event clock: %w", err)
	}
	var zero C
	for _, observed := range baselines {
		*observed.process = pidProcess[C]{known: true, start: observed.task.Start, cutoff: cutoff}
		observed.events = zero
	}
	return stamp, nil
}

func (p *Tracker[C, R]) prepareRows(stamp uint64) {
	clear(p.rows)
	p.rows = p.rows[:0]
	clear(p.included)
	p.included = p.included[:0]
	for i := range p.observed {
		observed := &p.observed[i]
		process := observed.process
		if !observed.live() {
			continue
		}
		if process.published && observed.events == process.previous {
			continue
		}
		p.included = append(p.included, observed)
	}
	slices.SortFunc(p.included, func(a, b *pidObservation[C]) int { return cmp.Compare(a.pid, b.pid) })
	for _, observed := range p.included {
		p.rows = append(p.rows, p.row(Row[C]{
			PID:      observed.pid,
			Start:    observed.task.Start,
			Comm:     observed.task.Comm,
			CT:       stamp,
			Current:  observed.events,
			Previous: observed.process.previous,
		}))
	}
}

func (p *Tracker[C, R]) Close() {
	if !p.closed.Swap(true) {
		// Revoking this generation also fences any in-flight publication.
		p.output.Close()
	}
}
