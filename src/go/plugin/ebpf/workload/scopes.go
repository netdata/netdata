// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"sort"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
)

// The publishers send only classification data. Kernel events identify the
// worker independently of the PID and path namespaces used by the publishers.
type appRow struct {
	PID  uint32 `json:"pid"`
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type cgroupRow struct {
	Pending bool              `json:"pending"`
	Cgroup  uint64            `json:"cgroup"`
	ID      string            `json:"id"`
	Service bool              `json:"service"`
	Labels  map[string]string `json:"labels"`
}

type ScopeClass uint8

const (
	Application ScopeClass = iota
	Cgroup
	ServiceScope
)

type scopeKey struct {
	class    ScopeClass
	id       string
	name     string
	cgroupID uint64
}

type scopeTotals struct {
	key             scopeKey
	labels          map[string]string
	counts          eventTotals
	active          bool
	outstanding     int
	dirty           bool
	baselineSamples uint8
	repeatTotal     bool
	unseenScans     int
}

// Release can run after removal or reclassification of the original scope.
// Keep exactly the references needed until that task is freed.
type appImage struct {
	process    native.ProcessIdentity
	generation uint64
}

func imageOf(e native.Event) appImage { return appImage{e.Process, e.ImageID} }

type exitGroups struct{ app, cg *scopeTotals }

type scopedCounts struct {
	series         map[scopeKey]*scopeTotals
	cgroups        map[uint64]*scopeTotals
	apps           map[appImage]*scopeTotals
	exits          map[native.ExitIdentity]exitGroups
	reader         native.ProcReader
	witness        map[uint32][]native.Event
	pending        []native.Event
	previousEnd    uint64
	cgroupOverflow bool
}

func newScopedCounts() *scopedCounts {
	return &scopedCounts{
		series:  make(map[scopeKey]*scopeTotals),
		cgroups: make(map[uint64]*scopeTotals),
		exits:   make(map[native.ExitIdentity]exitGroups),
		witness: make(map[uint32][]native.Event),
	}
}

func (s *scopedCounts) group(key scopeKey, labels map[string]string) *scopeTotals {
	t := s.series[key]
	if t == nil {
		t = &scopeTotals{key: key}
		s.series[key] = t
	}
	t.labels, t.active = labels, true
	return t
}

func (s *scopedCounts) setCgroups(rows []cgroupRow) {
	// Reject ambiguous aliases before exposing any of their measurements.
	indexes := make(map[uint64]int, len(rows))
	for i, row := range rows {
		if row.Cgroup == 0 || (!row.Pending && row.ID == "") {
			continue
		}
		if j, ok := indexes[row.Cgroup]; ok {
			if j >= 0 && (rows[j].ID != row.ID || rows[j].Service != row.Service || rows[j].Pending != row.Pending) {
				indexes[row.Cgroup] = -1
			}
		} else {
			indexes[row.Cgroup] = i
		}
	}
	next := make(map[uint64]*scopeTotals, len(indexes))
	for id, g := range s.cgroups {
		if g == nil {
			continue
		}
		g.active = false
		// Directory creation can race the discovery walk. Keep unmatched IDs
		// through a second complete snapshot; filtered directories never emit.
		if _, found := indexes[id]; !found && g.key.id == "" && g.unseenScans == 0 {
			g.unseenScans++
			next[id] = g
		}
	}
	for id, i := range indexes {
		if i < 0 {
			next[id] = nil
			continue
		}
		row := rows[i]
		if row.Pending {
			g := s.cgroups[id]
			if g == nil || g.key.id != "" {
				g = &scopeTotals{}
			}
			g.unseenScans = 0
			next[id] = g
			continue
		}
		class := Cgroup
		if row.Service {
			class = ServiceScope
		}
		key := scopeKey{class: class, id: row.ID, cgroupID: id}
		if before := s.cgroups[id]; before != nil && before.key.id == "" {
			// Preserve observed exits as well as counts: their release may
			// arrive after this first discovered directory disappears again.
			if existing := s.series[key]; existing != nil {
				for i, n := range before.counts {
					existing.counts[i] += n
				}
				existing.dirty = existing.dirty || before.dirty
				existing.outstanding += before.outstanding
				for id, pair := range s.exits {
					if pair.cg == before {
						pair.cg = existing
						s.exits[id] = pair
					}
				}
			} else {
				before.key = key
				s.series[key] = before
			}
		}
		next[id] = s.group(key, row.Labels)
	}
	s.cgroups = next
}

func (s *scopedCounts) withdrawCgroups() {
	for id, g := range s.cgroups {
		if g != nil {
			if g.key.id == "" {
				// Only complete scans age unmatched directory IDs.
				continue
			}
			g.active = false
		}
		delete(s.cgroups, id)
	}
}

func (s *scopedCounts) chargeCgroup(e native.Event, pin bool) {
	if e.CgroupID == 0 {
		return
	}
	g, found := s.cgroups[e.CgroupID]
	if !found {
		if len(s.cgroups) >= maxScopeEntries {
			s.cgroupOverflow = true
		} else {
			g = &scopeTotals{}
			s.cgroups[e.CgroupID] = g
		}
	}
	if !pin && e.Kind == native.TaskExit {
		e.ExitID = native.ExitIdentity{}
	}
	s.charge(e, g, false)
}

type eventTotals [native.ScopeTotalCount]uint64

func (totals *eventTotals) add(e native.Event) {
	totals[e.Kind]++
	if e.Kind < native.VFSRead || e.Kind > native.VFSFsync {
		return
	}
	switch {
	case e.Result < 0:
		totals[native.VFSReadError+(e.Kind-native.VFSRead)]++
	case e.Kind == native.VFSRead:
		totals[native.VFSReadBytes] += uint64(e.Result)
	case e.Kind == native.VFSWrite:
		totals[native.VFSWriteBytes] += uint64(e.Result)
	}
}

func (s *scopedCounts) charge(e native.Event, g *scopeTotals, app bool) {
	if e.ExitID != (native.ExitIdentity{}) && (e.Kind == native.TaskExit || e.Kind == native.TaskRelease) {
		pair := s.exits[e.ExitID]
		ref := &pair.cg
		if app {
			ref = &pair.app
		}
		if e.Kind == native.TaskRelease {
			// A release without an observed exit can belong to a task which
			// exited before probe attachment. Only its kernel cgroup is known.
			if *ref != nil {
				g = *ref
				g.outstanding--
				*ref = nil
			} else if app {
				g = nil
			}
		} else if g != nil && *ref == nil {
			*ref = g
			g.outstanding++
		}
		if pair.app == nil && pair.cg == nil {
			delete(s.exits, e.ExitID)
		} else {
			s.exits[e.ExitID] = pair
		}
	} else if app && e.Kind == native.TaskRelease {
		g = nil
	}
	if g != nil && e.Kind < native.EventKindCount && e.Kind != native.ProcWitness {
		g.counts.add(e)
		g.dirty = true
	}
}

func (s *scopedCounts) receive(e native.Event) {
	if e.Kind == native.ProcWitness {
		if s.reader != (native.ProcReader{}) && e.Reader == s.reader {
			s.witness[e.SubjectPID] = append(s.witness[e.SubjectPID], e)
		}
		return
	}
	s.chargeCgroup(e, true)
	if s.reader != (native.ProcReader{}) {
		s.pending = append(s.pending, e)
	} else if e.Kind == native.TaskRelease {
		s.charge(e, nil, true)
	}
}

// A release paired with a previously verified exit is independent of every
// in-flight app scan. Consume it before throwing away uncertain assignments.
func (s *scopedCounts) finishVerifiedReleases() {
	for _, e := range s.pending {
		if e.Kind == native.TaskRelease && s.exits[e.ExitID].app != nil {
			s.charge(e, nil, true)
		}
	}
}

func (s *scopedCounts) clearAppAssignments() {
	for _, g := range s.apps {
		g.active = false
	}
	s.apps = nil
}

func (s *scopedCounts) setReader(r native.ProcReader) {
	s.clearAppAssignments()
	s.reader = r
	clear(s.witness)
	s.pending = nil
	s.previousEnd = 0
}

type observedApp struct {
	group *scopeTotals
	at    uint64
}

// The two stat reads bracket every input used to classify the worker. Reject
// a switch of executable or a partially committed exec during that window.
func verifiedImage(events []native.Event, row appRow) (native.Event, bool) {
	var match native.Event
	matches := 0
	for _, w := range events {
		if w.TimeNS < row.From || w.TimeNS > row.To {
			continue
		}
		if w.Process.TGID == 0 || (matches != 0 && imageOf(match) != imageOf(w)) {
			return native.Event{}, false
		}
		match = w
		matches++
	}
	return match, matches >= 2
}

func (s *scopedCounts) setApps(rows []appRow, end uint64) {
	for _, g := range s.apps {
		g.active = false
	}
	observed := make(map[appImage]observedApp, len(rows))
	next := make(map[appImage]*scopeTotals, len(rows))
	byLifetime := make(map[native.ProcessIdentity]*scopeTotals, len(rows))
	for _, row := range rows {
		if row.ID == "" || row.Name == "" || row.From > row.To || row.To > end {
			continue
		}
		match, ok := verifiedImage(s.witness[row.PID], row)
		if !ok {
			continue
		}
		g := s.group(scopeKey{class: Application, id: row.ID, name: row.Name}, nil)
		image := imageOf(match)
		observed[image] = observedApp{g, match.TimeNS}
		next[image] = g
		byLifetime[match.Process] = g
	}
	// Ring reservations on different CPUs can be committed in a different
	// order from the timestamps. Process each exit before its release.
	sort.SliceStable(s.pending, func(i, j int) bool { return s.pending[i].TimeNS < s.pending[j].TimeNS })
	keep := s.pending[:0]
	for _, e := range s.pending {
		if e.TimeNS > end {
			keep = append(keep, e)
			continue
		}
		g := s.apps[imageOf(e)]
		if obs, ok := observed[imageOf(e)]; ok && (g == nil || e.TimeNS >= obs.at) {
			g = obs.group
		}
		// A fork followed by exec normally gets its first app assignment in
		// the new image. Only the process start follows that first assignment.
		if g == nil && e.Kind == native.ProcessStart {
			g = byLifetime[e.Process]
		}
		// An event can follow this PID's position in the directory scan. Give
		// the next complete scan a chance to identify that same worker.
		if g == nil && e.TimeNS > s.previousEnd && s.exits[e.ExitID].app == nil {
			keep = append(keep, e)
			continue
		}
		s.charge(e, g, true)
	}
	s.pending = keep
	s.apps = next
	s.previousEnd = end
	for pid, events := range s.witness {
		remaining := events[:0]
		for _, w := range events {
			if w.TimeNS > end {
				remaining = append(remaining, w)
			}
		}
		if len(remaining) == 0 {
			delete(s.witness, pid)
		} else {
			s.witness[pid] = remaining
		}
	}
}
