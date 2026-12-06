// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
)

type vfsCounterReader interface {
	Drain() (vfs.WitnessBatch, error)
	SetWitnessReader(process.ProcReader) error
	ReadApps() ([]vfs.AppCounter, error)
	ReadTerminalApps() ([]vfs.AppCounter, error)
	DeleteApp(process.ProcessIdentity, uint64) error
	DeleteCgroup(uint64) error
	ReadCgroups() ([]vfs.CgroupCounter, error)
	ScopeFailures() (vfs.ScopeFailures, error)
}

type vfsBaseline struct {
	totals vfs.Snapshot
	skip   bool
}

type vfsCgroupBaseline struct {
	vfsBaseline
	discoveryStarted bool
}

type vfsAppTail struct {
	owner    *scopeTotals
	baseline vfsBaseline
	end      uint64
}

type vfsScopes struct {
	reader           vfsCounterReader
	witnesses        map[uint32][]vfs.Witness
	appBaselines     map[appImage]vfsBaseline
	appTails         map[appImage]vfsAppTail
	appScanEnd       uint64
	cgroupBaselines  map[uint64]vfsCgroupBaseline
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
		cgroupBaselines: make(map[uint64]vfsCgroupBaseline),
	}
}

// A snapshot from an earlier witness can arrive after a baseline read. Keep
// the later cursor in that case. Terminal keys keep their counts until settled.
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

func (v *vfsScopes) clearApps(assigned map[appImage]*scopeTotals) error {
	// The lost or replaced publisher supplies no new cut. The previously
	// accepted scan can still cover activity after its closing witnesses.
	err := v.finishOmittedApps(assigned, nil, v.appScanEnd)
	clear(v.witnesses)
	v.rebaseApps = true
	return err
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
	var retryErr error
	for image, assignment := range found {
		if _, pending := v.appTails[image]; pending && assignment.key.id != "" {
			retryErr = v.settleOmittedApps()
			break
		}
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
		// A later verified assignment closes the old, still unproved cut.
		// Its owner must be able to settle a subsequent omission separately.
		if tail, pending := v.appTails[image]; pending {
			tail.owner.outstanding--
			delete(v.appTails, image)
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
	v.appScanEnd = max(v.appScanEnd, end)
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
	return errors.Join(retryErr, err)
}

func (v *vfsScopes) finishOmittedApps(previous, next map[appImage]*scopeTotals, end uint64) error {
	var added, overflow bool
	for image, owner := range previous {
		if _, pending := v.appTails[image]; pending || next[image] != nil {
			continue
		}
		if len(v.appTails) >= maxScopeEntries {
			v.skipAppDelta(image)
			overflow = true
			continue
		}
		if v.appTails == nil {
			v.appTails = make(map[appImage]vfsAppTail)
		}
		v.appTails[image] = vfsAppTail{owner: owner, baseline: v.appBaselines[image], end: end}
		owner.outstanding++
		added = true
	}
	var err error
	if added {
		err = v.settleOmittedApps()
	}
	if overflow {
		err = errors.Join(err, fmt.Errorf("VFS exceeded %d pending app counter cuts", maxScopeEntries))
	}
	return err
}

func (v *vfsScopes) settleOmittedApps() error {
	if len(v.appTails) == 0 {
		return nil
	}
	rows, err := v.reader.ReadApps()
	if err != nil {
		for image, tail := range v.appTails {
			if baseline, counted := v.appBaselines[image]; counted && baseline == tail.baseline {
				v.skipAppDelta(image)
			}
		}
		return fmt.Errorf("reading VFS counters for apps missing from the completed scan: %w", err)
	}
	var retry map[appImage]vfsAppTail
	for _, row := range rows {
		image := appImage{row.Process, row.ImageID}
		tail, found := v.appTails[image]
		if !found {
			continue
		}
		delete(v.appTails, image)
		if !row.CountsValid && row.TerminalNS != 0 {
			if retry == nil {
				retry = make(map[appImage]vfsAppTail)
			}
			retry[image] = tail
			continue
		}
		v.settleAppTail(image, row, tail)
	}
	for _, tail := range v.appTails {
		tail.owner.outstanding--
	}
	v.appTails = retry
	return nil
}

func (v *vfsScopes) settleAppTail(image appImage, row vfs.AppCounter, tail vfsAppTail) {
	// Later reads can still settle the old cut when all activity belongs
	// before it. The terminal fence also proves this if LastNS saturated.
	current := v.appBaselines[image] == tail.baseline
	if row.CountsValid && (row.LastNS <= tail.end || (row.TerminalNS != 0 && row.TerminalNS <= tail.end)) {
		tail.owner.addVFS(tail.baseline.advance(row.Counts))
		if current {
			v.appDelta(image, row.Counts)
		}
	} else if current {
		v.skipAppDelta(image)
	}
	tail.owner.outstanding--
}

func (v *vfsScopes) reclaimApps(c *scopedCounts) error {
	rows, err := v.reader.ReadTerminalApps()
	if err != nil {
		return errors.Join(fmt.Errorf("reading terminal VFS app counters: %w", err), v.settleOmittedApps())
	}
	var firstError error
	for _, row := range rows {
		image := appImage{row.Process, row.ImageID}
		if !row.CountsValid || row.TerminalNS == 0 {
			continue
		}
		if tail, pending := v.appTails[image]; pending {
			v.settleAppTail(image, row, tail)
			delete(v.appTails, image)
		}
		// Pending scans may still carry older cuts. A currently classified
		// image can settle its final delta through the next accepted omission.
		if c.reader.TID != 0 && (row.TerminalNS > v.appScanEnd || c.apps[image] != nil) {
			continue
		}
		if err := v.reader.DeleteApp(image.process, image.generation); err != nil {
			if firstError == nil {
				firstError = fmt.Errorf("reclaiming VFS counter for app image %v: %w", image, err)
			}
			continue
		}
		delete(v.appBaselines, image)
	}
	// Retry failed omission reads even after the publisher has gone away.
	// This also releases a pin when the omitted image never had a native row.
	return errors.Join(firstError, v.settleOmittedApps())
}

type vfsCgroupRead struct {
	unreadable []uint64
	terminal   []uint64
}

// Capture cgroup deltas before applying a change in discovery metadata.
// Unknown IDs still use the normal pending-directory discovery window.
func (v *vfsScopes) readCgroups(c *scopedCounts) (vfsCgroupRead, error) {
	rows, err := v.reader.ReadCgroups()
	if err != nil {
		return vfsCgroupRead{}, fmt.Errorf("reading VFS cgroup counters: %w", err)
	}
	var read vfsCgroupRead
	for _, row := range rows {
		base, known := v.cgroupBaselines[row.ID]
		group, observed := c.cgroups[row.ID]
		base.discoveryStarted = base.discoveryStarted || observed
		if v.rebaseCgroups || (v.skipNewCgroups && !known) {
			base.skip = true
		}
		if !row.CountsValid {
			v.cgroupBaselines[row.ID] = base
			read.unreadable = append(read.unreadable, row.ID)
			continue
		}
		delta := base.advance(row.Counts)
		if delta != (vfs.Snapshot{}) {
			// A baseline seeded across a gap does not start discovery. A
			// terminal row can start its first window, but cannot reopen it.
			if !observed && (row.TerminalNS == 0 || !base.discoveryStarted) {
				group = c.cgroupFor(row.ID)
				base.discoveryStarted = base.discoveryStarted || group != nil
			}
			group.addVFS(delta)
		}
		v.cgroupBaselines[row.ID] = base
		if row.TerminalNS != 0 {
			read.terminal = append(read.terminal, row.ID)
		}
	}
	v.rebaseCgroups = false
	v.skipNewCgroups = false
	return read, nil
}

func (v *vfsScopes) reclaimCgroups(terminal []uint64) error {
	var firstError error
	for _, id := range terminal {
		if err := v.reader.DeleteCgroup(id); err != nil {
			if firstError == nil {
				firstError = fmt.Errorf("reclaiming VFS counter for cgroup %d: %w", id, err)
			}
			continue
		}
		delete(v.cgroupBaselines, id)
	}
	return firstError
}

func (v *vfsScopes) setCgroups(c *scopedCounts, m *classification) error {
	read, err := v.readCgroups(c)
	if err != nil {
		for id := range c.cgroups {
			read.unreadable = append(read.unreadable, id)
		}
	}
	// A torn read matters only if the cgroup's published scope changes.
	// An unresolved directory can still move into its first known scope.
	before := make(map[uint64]*scopeTotals, len(read.unreadable))
	for _, id := range read.unreadable {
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
				base.discoveryStarted = true
				base.skip = true
				v.cgroupBaselines[id] = base
			} else {
				// These metadata IDs may have no native entry. Seed any
				// previously unseen entries at the next readable snapshot.
				v.skipNewCgroups = true
			}
		}
	}
	return errors.Join(err, v.reclaimCgroups(read.terminal))
}

func (v *vfsScopes) reportFailures(warn func(string, ...any)) {
	f, err := v.reader.ScopeFailures()
	if err != nil {
		warn("reading VFS scope map failures: %v", err)
		return
	}
	old := v.reportedFailures
	if f != old {
		warn("VFS scope map capture failures: %d cgroup inserts, %d app inserts, %d unstable app identities, %d app lifetime failures, %d skipped lifetime probe invocations",
			f.CgroupFailures-old.CgroupFailures, f.AppFailures-old.AppFailures, f.UnstableApps-old.UnstableApps,
			f.ImageLifetimeFailures-old.ImageLifetimeFailures, f.MissedLifetimeProbes-old.MissedLifetimeProbes)
		v.reportedFailures = f
	}
}
