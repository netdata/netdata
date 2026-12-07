// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
)

type pidOutput = pidtracker.Output[pidshm.CachestatRow]

type threadBaseline struct {
	tgid         uint32
	start, entry uint64
	counters     native.Snapshot
}

type processSample struct {
	row        pidshm.CachestatRow
	delta      native.Snapshot // verified activity since the last successful publication
	startKnown bool            // row.Start is a verified leader start time
	// A process may have many TIDs. Read the leader identity just once per scan.
	leader taskidentity.Stat
}

type pidTracker struct {
	reader               native.ThreadReader
	output               pidOutput
	threads, nextThreads map[uint32]threadBaseline
	groups, nextGroups   map[uint32]processSample
	rows                 []pidshm.CachestatRow
	task                 func(tgid, tid uint32) taskidentity.Stat
	maxGroups            int
}

func newPIDTracker() *pidTracker {
	return &pidTracker{
		threads: make(map[uint32]threadBaseline), nextThreads: make(map[uint32]threadBaseline),
		groups: make(map[uint32]processSample), nextGroups: make(map[uint32]processSample),
		task: taskidentity.Read, maxGroups: pidshm.MaxRows,
	}
}

func (p *pidTracker) Close() { p.output.Close() }

func (p *pidTracker) Collect(ctx context.Context) error {
	finishScan := p.output.BeginScan()
	defer finishScan()
	samples, err := p.reader.ReadPIDs()
	if err != nil {
		// Incomplete scans cannot establish a delta or expose a live snapshot.
		p.output.Invalidate()
		clear(p.threads)
		clear(p.groups)
		return fmt.Errorf("read PID map: %w", err)
	}
	stamp, err := taskidentity.PublicationTime()
	if err != nil {
		p.output.Invalidate()
		return err
	}
	return p.collect(ctx, samples, stamp, p.reader.DeleteTID, p.output.Publish)
}

func (p *pidTracker) collect(ctx context.Context, samples []native.PIDSnapshot, stamp uint64, discard func(uint32) error, publish func([]pidshm.CachestatRow) error) error {
	rows, scanErr := p.scan(ctx, samples, stamp, discard)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := publish(rows); err != nil {
		return fmt.Errorf("publish PID snapshot: %w", err)
	}
	// Commit only the rows consumers can see. Keep withheld groups and
	// failed publications pending while their process identity still matches.
	for _, row := range rows {
		if row.CT == 0 {
			continue
		}
		g := p.groups[row.PID]
		g.row.Previous = row.Current
		g.delta = native.Snapshot{}
		p.groups[row.PID] = g
	}
	return scanErr
}

func (p *pidTracker) observeProcess(pid uint32, replacements *map[uint32]uint64) processSample {
	g := processSample{leader: p.task(pid, pid)}
	g.row.Start = g.leader.Start
	g.startKnown = g.leader.Present && g.leader.Err == nil
	prev, hadPrevious := p.groups[pid]
	if g.startKnown {
		previous, known := prev.row.Start, prev.startKnown
		if !known {
			// A failed deletion can keep the leader TID after its group is gone.
			if thread, ok := p.threads[pid]; ok && thread.tgid == pid {
				previous, known = thread.start, true
			}
		}
		if known && g.row.Start > previous {
			if *replacements == nil {
				*replacements = make(map[uint32]uint64)
			}
			(*replacements)[pid] = max((*replacements)[pid], g.row.Start)
		}
	}
	if hadPrevious && (g.leader.Err != nil || prev.row.Start == g.row.Start) {
		g.row.Start = prev.row.Start
		g.startKnown = g.startKnown || prev.startKnown
		g.row.Previous = prev.row.Previous
		g.row.Comm = prev.row.Comm
		g.delta = prev.delta
	}
	return g
}

func (p *pidTracker) scan(ctx context.Context, samples []native.PIDSnapshot, stamp uint64, discard func(uint32) error) ([]pidshm.CachestatRow, error) {
	clear(p.nextThreads)
	clear(p.nextGroups)
	p.rows = p.rows[:0]
	var firstErr error
	var replacements map[uint32]uint64
	// A live leader may have no BPF key of its own. Reserve pending rows
	// first so an exiting worker or a full map cannot displace verified work.
	for pid, prev := range p.groups {
		if prev.delta == (native.Snapshot{}) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g := p.observeProcess(pid, &replacements)
		if g.delta == (native.Snapshot{}) || g.leader.Gone {
			continue
		}
		if g.leader.Present {
			g.row.PID = pid
		}
		if firstErr == nil {
			firstErr = g.leader.Err
		}
		p.nextGroups[pid] = g
	}
	for _, s := range samples {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g, seen := p.nextGroups[s.TGID]
		if !seen {
			g = p.observeProcess(s.TGID, &replacements)
		}
		task := g.leader
		if s.TID != s.TGID {
			task = p.task(s.TGID, s.TID)
		}
		prev, hadPrevious := p.threads[s.TID]
		if err := cmp.Or(task.Err, g.leader.Err); !task.Gone && err != nil {
			if !seen && len(p.nextGroups) < p.maxGroups {
				p.nextGroups[s.TGID] = g
			}
			if hadPrevious {
				p.nextThreads[s.TID] = prev
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		replaced := hadPrevious && (prev.tgid != s.TGID || prev.start != task.Start)
		if task.Gone || (replaced && prev.entry == s.Created) {
			// A base map slot retains its original TGID and creation timestamp.
			// Let the next event initialize a clean slot for the new task.
			if err := discard(s.TID); err != nil {
				if hadPrevious {
					p.nextThreads[s.TID] = prev
				}
				if firstErr == nil {
					firstErr = fmt.Errorf("discard stale map entry: %w", err)
				}
			}
			continue
		}
		if !g.leader.Present {
			continue
		}
		if !seen && len(p.nextGroups) == p.maxGroups {
			if firstErr == nil {
				firstErr = fmt.Errorf("PID snapshot capacity of %d processes reached", p.maxGroups)
			}
			continue
		}
		if hadPrevious && !replaced && prev.entry == s.Created {
			addDeltas(&g.delta, s.Counters, prev.counters, pidCounterDiff)
		}
		p.nextThreads[s.TID] = threadBaseline{s.TGID, task.Start, s.Created, s.Counters}
		g.row.PID = s.TGID
		if s.TID == s.TGID || g.row.Comm == "" {
			g.row.Comm = s.Comm
		}
		p.nextGroups[s.TGID] = g
	}
	for pid, g := range p.nextGroups {
		if g.row.PID == 0 {
			continue
		}
		if replaced := replacements[pid]; replaced != 0 {
			if replaced > g.row.Start {
				continue
			}
			delete(replacements, pid)
		}
		// Preserve already observed activity when a member thread exits.
		// The v6 current/previous counters are 32-bit, as in the shipped ABI.
		g.row.Current = pidshm.Counters{
			MarkPageAccessed:   g.row.Previous.MarkPageAccessed + uint32(g.delta.MarkPageAccessed),
			MarkBufferDirty:    g.row.Previous.MarkBufferDirty + uint32(g.delta.MarkBufferDirty),
			AddToPageCacheLRU:  g.row.Previous.AddToPageCacheLRU + uint32(g.delta.AddToPageCacheLru),
			AccountPageDirtied: g.row.Previous.AccountPageDirtied + uint32(g.delta.AccountPageDirtied),
		}
		ratio, totals := pageCacheActivity(g.delta)
		g.row.Ratio = int64(ratio)
		g.row.Hit, g.row.Miss, g.row.Dirty = int64(totals.hits), int64(totals.misses), int64(totals.dirty)
		// Stamp all rows from this scan together for older v6 readers.
		// Counting an interval once across cgroup moves requires per-PID tracking in the reader.
		g.row.CT = stamp
		p.nextGroups[pid] = g
		p.rows = append(p.rows, g.row)
	}
	// An observed replacement can fence peer rows even without cachestat
	// measurements. Zero CT marks identity evidence for pidpublish only.
	for pid, start := range replacements {
		p.rows = append(p.rows, pidshm.CachestatRow{PID: pid, Start: start})
	}
	slices.SortFunc(p.rows, func(a, b pidshm.CachestatRow) int { return cmp.Compare(a.PID, b.PID) })
	p.threads, p.nextThreads = p.nextThreads, p.threads
	p.groups, p.nextGroups = p.nextGroups, p.groups
	return p.rows, firstErr
}

// The kernel increments uint32 counters per CPU. A decrease in their sum
// within one verified TID and map generation means a CPU counter wrapped.
func pidCounterDiff(current, previous uint64) uint64 {
	if current >= previous {
		return current - previous
	}
	return uint64(uint32(current - previous))
}
