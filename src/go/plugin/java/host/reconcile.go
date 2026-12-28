// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// refresh lists the JVMs and brings the displayed state and the admissions in
// step. It queues the JVMs that can be attached to. A failed list changes
// nothing, so exports of known JVMs are still accepted.
func (h *Host) refresh(ctx context.Context) {
	h.loads.Lock()
	defer h.loads.Unlock()
	h.mu.Lock()
	reg := h.registration
	h.mu.Unlock()
	var tried attempts
	if reg != nil {
		tried = reg.tried
	}
	listed, err := jvm.List(ctx, h.sys.ProcDir)
	var marked []procfs.ID
	if err == nil {
		marked, err = marker.Living(h.sys.ProcDir, h.sys.MarkerDir)
	}
	if ctx.Err() != nil {
		return
	}
	h.setListError(err)
	if err != nil {
		if reg != nil {
			reg.pending = nil
		}
		return
	}
	for id := range tried {
		if tried[id].Status != statusAttaching && procfs.Exited(h.sys.ProcDir, id) {
			delete(tried, id)
		}
	}
	targets := make(map[procfs.ID]targetState, len(listed))
	var pending []jvm.Process
	for _, p := range listed {
		t := h.describe(reg, p, slices.Contains(marked, p.ID), tried[p.ID])
		targets[p.ID] = t
		if t.Status == statusQueued {
			pending = append(pending, p)
		}
	}
	h.replaceTargets(reg, targets, marked)
	if reg != nil {
		reg.enqueue(pending)
	}
}

// enqueue replaces the queue. The caller holds loads.
func (reg *Registration) enqueue(pending []jvm.Process) {
	reg.pending = pending
	select {
	case reg.queued <- struct{}{}:
	default:
	}
}

// describe decides what to show for a listed JVM and what may happen to it.
func (h *Host) describe(reg *Registration, p jvm.Process, marked bool, attempt protocol.AttachResult) targetState {
	if reg == nil {
		return unmonitored(p, marked || jvm.HasAgentThread(h.sys.ProcDir, p.PID))
	}
	t := targetState{
		Process:     p,
		MayBeLoaded: marked || attempt.Status == statusAttaching || attempt.Status == protocol.Attached,
	}
	if marked && attempt.Status == protocol.Blocked {
		// Another installation has loaded the agent since the refusal.
		attempt = protocol.AttachResult{}
	}
	switch {
	case !reg.selects(p.Application):
		t.Status, t.Detail = statusExcluded, detailExcluded
	case !p.Eligible:
		t.Status, t.Detail = statusUnsupported, p.Reason
	case attempt.Status == statusAttaching:
		t.Status, t.Detail = attempt.Status, attempt.Detail
	case !marked && (attempt.Status == protocol.Attached || jvm.HasAgentThread(h.sys.ProcDir, p.PID)):
		// Somebody removed the marker, and the receiver accepts only marked JVMs.
		t.Status, t.Detail, t.MayBeLoaded = protocol.Unknown, detailPriorLoad, true
	case attempt.Status != "":
		t.Status, t.Detail = attempt.Status, attempt.Detail
	case !marked:
		t.Status = statusQueued
	case jvm.HasAgentThread(h.sys.ProcDir, p.PID):
		t.Status = protocol.Attached
	default:
		// An earlier version loaded the agent, or the load never finished.
		t.Status, t.Detail = protocol.Unknown, detailPriorLoad
	}
	return t
}

// replaceTargets shows the listed JVMs and ends every admission that they do not
// confirm. A marked JVM missing from the list may still be running, so it keeps
// its admission.
func (h *Host) replaceTargets(reg *Registration, targets map[procfs.ID]targetState, marked []procfs.ID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.registration != reg {
		// The change has requested another list.
		return
	}
	for _, id := range marked {
		if _, listed := targets[id]; listed {
			continue
		}
		known, ok := h.targets[id]
		if !ok {
			known.Process = jvm.Process{
				ID:          id,
				Application: jvm.UnnamedApplication,
			}
		}
		known.Status, known.Detail, known.MayBeLoaded = statusUnverified, detailMissing, true
		switch {
		case reg == nil:
			known = unmonitored(known.Process, true)
		case !reg.selects(known.Application):
			known.Status, known.Detail = statusExcluded, detailExcluded
		}
		targets[id] = known
	}
	h.targets = targets
	if reg == nil {
		return
	}
	for id, t := range targets {
		if t.collectable() && t.Status != statusUnverified {
			reg.ingress.Restore(id.String(), t.Application)
		}
	}
	for _, instance := range reg.ingress.Instances() {
		id, _ := procfs.ParseID(instance)
		if t, ok := targets[id]; !ok || !t.collectable() {
			reg.revoke(instance)
		}
	}
}
