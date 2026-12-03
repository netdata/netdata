// SPDX-License-Identifier: GPL-3.0-or-later

package process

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
	Cgroup  uint64            `json:"cgroup"`
	ID      string            `json:"id"`
	Service bool              `json:"service"`
	Labels  map[string]string `json:"labels"`
}

type scopeClass uint8

const (
	application scopeClass = iota
	cgroup
	service
)

type scopeKey struct {
	class    scopeClass
	id       string
	name     string
	cgroupID uint64
}

type scopeTotals struct {
	key         scopeKey
	labels      map[string]string
	counts      [5]uint64
	active      bool
	outstanding int
	dirty       bool
}

// Release can run after removal or reclassification of the original scope.
// Keep exactly the references needed until that task is freed.
type exitGroups struct{ app, cg *scopeTotals }

type scopedCounts struct {
	series      map[scopeKey]*scopeTotals
	cgroups     map[uint64]*scopeTotals
	apps        map[native.ProcessIdentity]*scopeTotals
	exits       map[native.ExitIdentity]exitGroups
	reader      native.ProcReader
	witness     map[uint32][]native.Event
	pending     []native.Event
	previousEnd uint64
}

func newScopedCounts() *scopedCounts {
	return &scopedCounts{
		series:  make(map[scopeKey]*scopeTotals),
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
	for _, g := range s.cgroups {
		g.active = false
	}
	next := make(map[uint64]*scopeTotals, len(rows))
	for _, row := range rows {
		if row.Cgroup == 0 || row.ID == "" {
			continue
		}
		if old, ok := next[row.Cgroup]; ok {
			// An aliased directory cannot identify two distinct chart targets.
			if old != nil && (old.key.id != row.ID || (old.key.class == service) != row.Service) {
				old.active = false
				next[row.Cgroup] = nil
			}
			continue
		}
		class := cgroup
		if row.Service {
			class = service
		}
		next[row.Cgroup] = s.group(scopeKey{class: class, id: row.ID, cgroupID: row.Cgroup}, row.Labels)
	}
	s.cgroups = next
}

func countIndex(kind native.EventKind) int {
	switch kind {
	case native.ProcessStart:
		return 0
	case native.ThreadStart:
		return 1
	case native.TaskExit:
		return 2
	case native.TaskRelease:
		return 3
	case native.FailedCreate:
		return 4
	default:
		return -1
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
	if i := countIndex(e.Kind); i >= 0 && g != nil {
		g.counts[i]++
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
	s.charge(e, s.cgroups[e.CgroupID], false)
	if s.reader != (native.ProcReader{}) {
		s.pending = append(s.pending, e)
	} else if e.Kind == native.TaskRelease {
		s.charge(e, nil, true)
	}
}

// Account for final events from known workers before withdrawing a publisher.
func (s *scopedCounts) finishReader() {
	sort.SliceStable(s.pending, func(i, j int) bool { return s.pending[i].TimeNS < s.pending[j].TimeNS })
	for _, e := range s.pending {
		s.charge(e, s.apps[e.Process], true)
	}
}

func (s *scopedCounts) setReader(r native.ProcReader) {
	for _, g := range s.apps {
		g.active = false
	}
	s.apps = nil
	s.reader = r
	clear(s.witness)
	s.pending = nil
	s.previousEnd = 0
}

type observedApp struct {
	group *scopeTotals
	at    uint64
}

func (s *scopedCounts) setApps(rows []appRow, end uint64) {
	for _, g := range s.apps {
		g.active = false
	}
	observed := make(map[native.ProcessIdentity]observedApp, len(rows))
	next := make(map[native.ProcessIdentity]*scopeTotals, len(rows))
	for _, row := range rows {
		if row.ID == "" || row.Name == "" || row.From > row.To || row.To > end {
			continue
		}
		var match native.Event
		for _, w := range s.witness[row.PID] {
			if w.TimeNS < row.From || w.TimeNS > row.To {
				continue
			}
			if match.Process.TGID != 0 && match.Process != w.Process {
				match = native.Event{}
				break
			}
			match = w
		}
		if match.Process.TGID == 0 {
			continue
		}
		g := s.group(scopeKey{class: application, id: row.ID, name: row.Name}, nil)
		observed[match.Process] = observedApp{g, match.TimeNS}
		next[match.Process] = g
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
		g := s.apps[e.Process]
		if obs, ok := observed[e.Process]; ok && (g == nil || e.TimeNS >= obs.at) {
			g = obs.group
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
