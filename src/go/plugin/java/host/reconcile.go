// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// refresh lists the JVMs, brings the admissions in step and queues the JVMs for the
// helper. A failed list ends only the admissions of JVMs that have exited, so exports
// of the others are still accepted. It returns when the next list is due.
func (h *Host) refresh(ctx context.Context) time.Duration {
	due := h.sys.Interval
	options := optionReader{
		dir: h.sys.UnitDir,
		now: h.sys.Now(),
	}
	defer h.report()
	h.tasks.Lock()
	defer h.tasks.Unlock()
	h.mu.Lock()
	clear(h.adopted)
	h.mu.Unlock()
	listed, marked, err := h.list(ctx)
	if ctx.Err() != nil {
		return due
	}
	exited := h.forgetExited()
	if err != nil {
		h.pending = nil
		h.setListError(err)
		return due
	}
	targets := make([]*target, 0, len(listed))
	withAgent := make(map[procfs.ID]bool)
	for _, p := range listed {
		t := &target{
			Process: p,
			marked:  slices.Contains(marked, p.ID),
			agent:   jvm.ReadAgent(h.sys.ProcDir, p.PID),
		}
		if t.marked || !t.agent.Running {
			t.option = options.read(p)
		}
		if p.Reason == jvm.ReasonStarting {
			due = min(due, jvm.StartupAge-p.Age)
		}
		if t.agent.Running {
			withAgent[t.ID] = true
		}
		targets = append(targets, t)
	}
	if wait := h.discovery.Listed(listed, withAgent); wait > 0 {
		// An application gets its job earlier when its agent starts. Nothing announces that.
		due = min(due, wait, h.sys.LookInterval)
	}
	h.commit(targets, marked, exited)
	signal(h.queued)
	return due
}

// list returns the JVMs, and the processes that may have the agent.
func (h *Host) list(ctx context.Context) ([]jvm.Process, []procfs.ID, error) {
	listed, err := jvm.List(ctx, h.sys.ProcDir)
	if err != nil {
		return nil, nil, err
	}
	// Reading takes a while. A JVM must not stand beside the one that has replaced it.
	listed = slices.DeleteFunc(listed, func(p jvm.Process) bool { return procfs.Exited(h.sys.ProcDir, p.ID) })
	marked, err := marker.Living(h.sys.ProcDir, h.sys.MarkerDir)
	return listed, marked, err
}

// List returns the JVMs that run now, without any effect.
func (h *Host) List(ctx context.Context) ([]jvm.Process, error) {
	if h.failed() {
		return nil, ErrStopped
	}
	listed, _, err := h.list(ctx)
	return listed, err
}

// commit replaces what is known about the JVMs. A JVM missing from the list may still
// be running, so a marked one keeps its admission, and only exited ones count as lost. The
// caller holds tasks.
func (h *Host) commit(targets []*target, marked, exited []procfs.ID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	known := h.targets
	h.targets = make(map[procfs.ID]*target, len(targets))
	for _, t := range targets {
		if _, ok := h.adopted[t.ID]; ok {
			t.agent = jvm.Agent{Running: true}
		}
		h.targets[t.ID] = t
	}
	for _, id := range marked {
		if h.targets[id] != nil {
			continue
		}
		t := &target{
			Process: jvm.Process{ID: id},
			marked:  true,
			missing: true,
		}
		if previous := known[id]; previous != nil {
			t.Process = previous.Process
		}
		h.targets[id] = t
		targets = append(targets, t)
	}
	labelJVMs(targets, known)
	now := h.sys.Now()
	for _, t := range targets {
		t.listed = now
		if previous := known[t.ID]; previous != nil {
			t.listed, t.successor = previous.listed, previous.successor
		}
	}
	for _, reg := range h.registrations {
		// After a failed list, the targets still contain JVMs that have exited.
		maps.DeleteFunc(reg.reported, func(id procfs.ID, status string) bool {
			gone := h.targets[id] == nil && slices.Contains(exited, id)
			if gone && status == protocol.Attached {
				reg.lost = append(reg.lost, lostJVM{
					start:   id.StartTime,
					noticed: now,
				})
			}
			return gone
		})
		reg.forgetRemoved(now)
	}
	h.listErr = nil
	h.full = len(marked) >= maxProducers

	h.replicas = make(map[jvm.Application][]*target)
	h.shared = make(map[string]bool)
	units := make(map[string]jvm.Application)
	for _, t := range targets {
		h.replicas[t.Application] = append(h.replicas[t.Application], t)
		if t.Unit == "" {
			continue
		}
		if first, ok := units[t.Unit]; ok && first != t.Application {
			h.shared[t.Unit] = true
		}
		units[t.Unit] = t.Application
	}
	h.pending = nil
	for _, t := range targets {
		a := h.assess(t)
		if a.wanted != nothing {
			h.pending = append(h.pending, t.Process)
		}
		if a.collects && !t.missing {
			h.collector(t.Application).ingress.Admit(t.ID.String(), t.Application.Name)
		}
	}
	for app, reg := range h.registrations {
		for _, instance := range reg.ingress.Instances() {
			id, _ := procfs.ParseID(instance)
			t := h.targets[id]
			if _, ok := h.adopted[id]; ok && t == nil && known[id] == nil {
				// It has started after this list. Any other one has exited, and the next
				// JVM of its service may continue its charts.
				continue
			}
			if t == nil || t.Application != app || !h.assess(t).collects {
				reg.revoke(instance)
			}
		}
	}
}

// forgetExited drops the attempts and admissions of processes that have exited, and
// returns these processes. It does not need a list. JVMs with the launch option are
// admitted without one, so they would add up while lists fail. The caller holds tasks.
func (h *Host) forgetExited() []procfs.ID {
	h.mu.Lock()
	var known []procfs.ID
	for _, reg := range h.registrations {
		known = slices.AppendSeq(known, maps.Keys(reg.tried))
		known = slices.AppendSeq(known, maps.Keys(reg.checked))
		known = slices.AppendSeq(known, maps.Keys(reg.reported))
		for _, instance := range reg.ingress.Instances() {
			id, _ := procfs.ParseID(instance)
			known = append(known, id)
		}
	}
	h.mu.Unlock()
	exited := slices.DeleteFunc(known, func(id procfs.ID) bool { return !procfs.Exited(h.sys.ProcDir, id) })
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, reg := range h.registrations {
		for _, id := range exited {
			delete(reg.tried, id)
			delete(reg.checked, id)
			reg.revoke(id.String())
		}
	}
	return exited
}

// setListError reports a changed cause once.
func (h *Host) setListError(err error) {
	h.mu.Lock()
	previous := h.listErr
	h.listErr = err
	h.mu.Unlock()
	if changed(previous, err) {
		h.log.Warningf("Java applications are not listed and no agent is loaded: %v", err)
	}
}
