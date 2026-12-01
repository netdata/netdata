// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
)

type threadBaseline struct {
	tgid         uint32
	start, entry uint64
	counters     native.Snapshot
}

type processSample struct {
	row   pidshm.CachestatRow
	delta native.Snapshot // verified activity since the last successful publication
	start uint64          // last verified leader start time
	// A process may have many TIDs. Read the leader identity just once per scan.
	leader taskidentity.Stat
}

type pidTracker struct {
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

func (c *Collector) collectPIDs(ctx context.Context) error {
	finishScan := c.contribution.BeginScan()
	defer finishScan()
	samples, err := c.reader.ReadPIDs()
	if err != nil {
		// Incomplete scans cannot establish a delta or expose a live snapshot.
		c.contribution.Invalidate()
		clear(c.pids.threads)
		clear(c.pids.groups)
		return fmt.Errorf("read PID map: %w", err)
	}
	stamp, err := taskidentity.PublicationTime()
	if err != nil {
		c.contribution.Invalidate()
		return err
	}
	return c.pids.collect(ctx, samples, stamp, c.reader.DeleteTID, c.contribution.Publish)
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
		g := p.groups[row.PID]
		g.row.Previous = row.Current
		g.delta = native.Snapshot{}
		p.groups[row.PID] = g
	}
	return scanErr
}

func (p *pidTracker) observeProcess(pid uint32) processSample {
	g := processSample{leader: p.task(pid, pid)}
	g.start = g.leader.Start
	if prev, ok := p.groups[pid]; ok && (g.leader.Err != nil || prev.start == g.start) {
		g.start = prev.start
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
	// A live leader may have no BPF key of its own. Reserve pending rows
	// first so an exiting worker or a full map cannot displace verified work.
	for pid, prev := range p.groups {
		if prev.delta == (native.Snapshot{}) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		g := p.observeProcess(pid)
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
			g = p.observeProcess(s.TGID)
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
		// The cgroup reader holds one watermark across all member PIDs.
		g.row.CT = stamp
		g.row.Start = g.start
		p.nextGroups[pid] = g
		p.rows = append(p.rows, g.row)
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
