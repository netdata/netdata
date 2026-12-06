// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
)

type vfsCounterReader interface {
	Drain() (vfs.WitnessBatch, error)
	SetWitnessReader(process.ProcReader) error
	ReadApps() ([]vfs.AppCounter, error)
	ReadCgroups() ([]vfs.CgroupCounter, error)
	ScopeFailures() (vfs.ScopeFailures, error)
}

type vfsBaseline struct {
	totals vfs.Snapshot
	skip   bool
}

type vfsScopes struct {
	reader           vfsCounterReader
	witnesses        map[uint32][]vfs.Witness
	appBaselines     map[appImage]vfsBaseline
	cgroupBaselines  map[uint64]vfsBaseline
	rebaseApps       bool
	hasAppScan       bool
	rebaseCgroups    bool
	skipNewCgroups   bool
	reportedFailures vfs.ScopeFailures
}

func newVFSScopes(reader vfsCounterReader) *vfsScopes {
	return &vfsScopes{
		reader:          reader,
		witnesses:       make(map[uint32][]vfs.Witness),
		appBaselines:    make(map[appImage]vfsBaseline),
		cgroupBaselines: make(map[uint64]vfsBaseline),
	}
}

// A snapshot from an earlier witness can arrive after a baseline read. Keep
// the later cursor in that case. These kernel keys persist until detach.
func (b *vfsBaseline) advance(totals vfs.Snapshot) vfs.Snapshot {
	if totals.ReadBytes < b.totals.ReadBytes || totals.WriteBytes < b.totals.WriteBytes {
		return vfs.Snapshot{}
	}
	delta := vfs.Snapshot{
		ReadBytes:  totals.ReadBytes - b.totals.ReadBytes,
		WriteBytes: totals.WriteBytes - b.totals.WriteBytes,
	}
	for i := range totals.Calls {
		if totals.Calls[i] < b.totals.Calls[i] || totals.Errors[i] < b.totals.Errors[i] {
			return vfs.Snapshot{}
		}
		delta.Calls[i] = totals.Calls[i] - b.totals.Calls[i]
		delta.Errors[i] = totals.Errors[i] - b.totals.Errors[i]
	}
	if b.skip {
		delta = vfs.Snapshot{}
	}
	*b = vfsBaseline{totals: totals}
	return delta
}

func (g *scopeTotals) addVFS(delta vfs.Snapshot) {
	if g == nil || delta == (vfs.Snapshot{}) {
		return
	}
	for i := range delta.Calls {
		g.counts[process.VFSRead+process.EventKind(i)] += delta.Calls[i]
		g.counts[process.VFSReadError+process.EventKind(i)] += delta.Errors[i]
	}
	g.counts[process.VFSReadBytes] += delta.ReadBytes
	g.counts[process.VFSWriteBytes] += delta.WriteBytes
	g.dirty = true
}

func (v *vfsScopes) appDelta(image appImage, counts vfs.Snapshot) vfs.Snapshot {
	base := v.appBaselines[image]
	delta := base.advance(counts)
	if base == (vfsBaseline{}) {
		// A proc witness can verify an image that has no kernel counter
		// entry. Do not retain its zero baseline after it exits.
		delete(v.appBaselines, image)
	} else {
		v.appBaselines[image] = base
	}
	return delta
}

func (v *vfsScopes) skipAppDelta(image appImage) {
	base := v.appBaselines[image]
	base.skip = true
	v.appBaselines[image] = base
}

func (v *vfsScopes) clearApps() {
	clear(v.witnesses)
	v.rebaseApps = true
}

func (v *vfsScopes) baselineApps() error {
	rows, err := v.reader.ReadApps()
	if err != nil {
		return fmt.Errorf("reading VFS app counter baselines: %w", err)
	}
	clear(v.appBaselines)
	for _, row := range rows {
		v.appBaselines[appImage{row.Process, row.ImageID}] = vfsBaseline{totals: row.Counts, skip: !row.CountsValid}
	}
	v.rebaseApps = false
	v.hasAppScan = false
	return nil
}

type vfsAssignment struct {
	key            scopeKey
	first, closing vfs.Witness
}

func vfsWitnessEvent(w vfs.Witness) process.Event { return w.Event }

func (v *vfsScopes) setApps(c *scopedCounts, rows []appRow, end uint64) error {
	found := make(map[appImage]vfsAssignment, len(rows))
	for _, row := range rows {
		if row.ID == "" || row.Name == "" || row.From > row.To || row.To > end {
			continue
		}
		first, closing, ok := verifiedImage(v.witnesses[row.PID], row, vfsWitnessEvent)
		if !ok {
			continue
		}
		image := imageOf(closing.Event)
		key := scopeKey{class: Application, id: row.ID, name: row.Name}
		if previous, ok := found[image]; ok && previous.key != key {
			found[image] = vfsAssignment{} // Conflicting classifications for the same image.
			continue
		}
		found[image] = vfsAssignment{key: key, first: first, closing: closing}
	}
	for _, g := range c.apps {
		g.active = false
	}
	next := make(map[appImage]*scopeTotals, len(found))
	for image, a := range found {
		if a.key.id == "" {
			// Conflicting witnesses supply no owner for this interval.
			delete(c.apps, image)
			continue
		}
		g := c.group(a.key, nil)
		previous := c.apps[image]
		if previous == nil {
			previous = g
			if v.hasAppScan && !v.appBaselines[image].skip {
				// With no assignment in the preceding scan we cannot backfill
				// a long-unclassified image. Its opening witness supplies a
				// safe lower bound while both reads prove the same image.
				if a.first.CountsValid {
					v.appDelta(image, a.first.Counts)
				} else {
					v.skipAppDelta(image)
				}
			}
		}
		if a.closing.CountsValid {
			// The closing witness is the boundary for a same-image change.
			previous.addVFS(v.appDelta(image, a.closing.Counts))
		} else if previous != g {
			// The association changed while this cut was unreadable. The
			// next good cut establishes a fresh baseline without guessing.
			v.skipAppDelta(image)
		}
		next[image] = g
	}
	err := v.finishOmittedApps(c.apps, next, end)
	c.apps = next
	v.hasAppScan = true
	for pid, ws := range v.witnesses {
		keep := ws[:0]
		for _, w := range ws {
			if w.Event.TimeNS > end {
				keep = append(keep, w)
			}
		}
		if len(keep) == 0 {
			delete(v.witnesses, pid)
		} else {
			v.witnesses[pid] = keep
		}
	}
	return err
}

func (v *vfsScopes) finishOmittedApps(previous, next map[appImage]*scopeTotals, end uint64) error {
	for image := range previous {
		if next[image] == nil {
			return v.settleOmittedApps(previous, next, end)
		}
	}
	return nil
}

func (v *vfsScopes) settleOmittedApps(previous, next map[appImage]*scopeTotals, end uint64) error {
	rows, err := v.reader.ReadApps()
	if err != nil {
		for image := range previous {
			if _, counted := v.appBaselines[image]; counted && next[image] == nil {
				v.skipAppDelta(image)
			}
		}
		return fmt.Errorf("reading VFS counters for apps missing from the completed scan: %w", err)
	}
	for _, row := range rows {
		image := appImage{row.Process, row.ImageID}
		g := previous[image]
		if g == nil || next[image] != nil {
			continue
		}
		// In particular, a process that exited between polls can no longer
		// provide a witness. Settle its accepted activity through this scan.
		if row.CountsValid && row.LastNS <= end {
			g.addVFS(v.appDelta(image, row.Counts))
		} else {
			v.skipAppDelta(image)
		}
	}
	return nil
}

// Capture cgroup deltas before applying a change in discovery metadata.
// Unknown IDs still use the normal pending-directory discovery window.
func (v *vfsScopes) readCgroups(c *scopedCounts) ([]uint64, error) {
	rows, err := v.reader.ReadCgroups()
	if err != nil {
		return nil, fmt.Errorf("reading VFS cgroup counters: %w", err)
	}
	var unreadable []uint64
	for _, row := range rows {
		base, known := v.cgroupBaselines[row.ID]
		if v.rebaseCgroups || (v.skipNewCgroups && !known) {
			base.skip = true
		}
		if !row.CountsValid {
			v.cgroupBaselines[row.ID] = base
			unreadable = append(unreadable, row.ID)
			continue
		}
		delta := base.advance(row.Counts)
		v.cgroupBaselines[row.ID] = base
		if delta != (vfs.Snapshot{}) {
			c.cgroupFor(row.ID).addVFS(delta)
		}
	}
	v.rebaseCgroups = false
	v.skipNewCgroups = false
	return unreadable, nil
}

func (v *vfsScopes) setCgroups(c *scopedCounts, m *classification) error {
	unreadable, err := v.readCgroups(c)
	if err != nil {
		for id := range c.cgroups {
			unreadable = append(unreadable, id)
		}
	}
	// A torn read matters only if the cgroup's published scope changes.
	// An unresolved directory can still move into its first known scope.
	before := make(map[uint64]*scopeTotals, len(unreadable))
	for _, id := range unreadable {
		if g, ok := c.cgroups[id]; ok && (g == nil || g.key.id != "") {
			before[id] = g
		}
	}
	if m.closed {
		c.withdrawCgroups()
	} else {
		c.setCgroups(m.cgroups)
	}
	for id, g := range before {
		if next, ok := c.cgroups[id]; !ok || next != g {
			if base, known := v.cgroupBaselines[id]; known {
				base.skip = true
				v.cgroupBaselines[id] = base
			} else {
				// These metadata IDs may have no native entry. Seed any
				// previously unseen entries at the next readable snapshot.
				v.skipNewCgroups = true
			}
		}
	}
	return err
}

func (v *vfsScopes) reportFailures(warn func(string, ...any)) {
	f, err := v.reader.ScopeFailures()
	if err != nil {
		warn("reading VFS scope map failures: %v", err)
		return
	}
	old := v.reportedFailures
	if f != old {
		warn("VFS scope map capture failures: %d cgroup inserts, %d app inserts, %d unstable app identities",
			f.CgroupFailures-old.CgroupFailures, f.AppFailures-old.AppFailures, f.UnstableApps-old.UnstableApps)
		v.reportedFailures = f
	}
}
