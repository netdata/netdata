// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// refresh lists the JVMs and brings the displayed state and the admissions in
// step. It returns the JVMs that can be attached to. A failed list changes
// nothing, so exports of known JVMs are still accepted.
func (c *Collector) refresh(ctx context.Context, tried attempts) []jvm.Process {
	listed, err := jvm.List(ctx, c.procDir)
	var marked []procfs.ID
	if err == nil {
		marked, err = marker.Living(c.procDir, c.markerDir)
	}
	if ctx.Err() != nil {
		return nil
	}
	c.setListError(err)
	if err != nil {
		return nil
	}
	for id := range tried {
		if tried[id].Status != statusAttaching && procfs.Exited(c.procDir, id) {
			delete(tried, id)
		}
	}
	targets := make(map[procfs.ID]targetState, len(listed))
	var pending []jvm.Process
	for _, p := range listed {
		t := c.describe(p, slices.Contains(marked, p.ID), tried[p.ID])
		targets[p.ID] = t
		if t.Status == statusQueued {
			pending = append(pending, p)
		}
	}
	c.replaceTargets(targets, marked)
	return pending
}

// describe decides what to show for a listed JVM and what may happen to it.
func (c *Collector) describe(p jvm.Process, marked bool, attempt protocol.AttachResult) targetState {
	t := targetState{
		Process:     p,
		MayBeLoaded: marked || attempt.Status == statusAttaching || attempt.Status == protocol.Attached,
	}
	if marked && attempt.Status == protocol.Blocked {
		// Another installation has loaded the agent since the refusal.
		attempt = protocol.AttachResult{}
	}
	switch {
	case !c.selects(p):
		t.Status, t.Detail = statusExcluded, detailExcluded
	case !p.Eligible:
		t.Status, t.Detail = statusUnsupported, p.Reason
	case attempt.Status == statusAttaching:
		t.Status, t.Detail = attempt.Status, attempt.Detail
	case !marked && (attempt.Status == protocol.Attached || jvm.HasAgentThread(c.procDir, p.PID)):
		// Somebody removed the marker, and the receiver accepts only marked JVMs.
		t.Status, t.Detail, t.MayBeLoaded = protocol.Unknown, detailPriorLoad, true
	case attempt.Status != "":
		t.Status, t.Detail = attempt.Status, attempt.Detail
	case !marked:
		t.Status = statusQueued
	case jvm.HasAgentThread(c.procDir, p.PID):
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
func (c *Collector) replaceTargets(targets map[procfs.ID]targetState, marked []procfs.ID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range marked {
		if _, listed := targets[id]; listed {
			continue
		}
		known, ok := c.targets[id]
		if !ok {
			known.Process = jvm.Process{
				ID:          id,
				Application: jvm.UnnamedApplication,
			}
		}
		known.Status, known.Detail, known.MayBeLoaded = statusUnverified, detailMissing, true
		if !c.selects(known.Process) {
			known.Status, known.Detail = statusExcluded, detailExcluded
		}
		targets[id] = known
	}
	for id, t := range targets {
		if t.collectable() && t.Status != statusUnverified {
			c.ingress.Restore(id.String(), t.Application)
		}
	}
	for _, instance := range c.ingress.Instances() {
		id, _ := procfs.ParseID(instance)
		if t, ok := targets[id]; !ok || !t.collectable() {
			c.revoke(id)
		}
	}
	c.targets = targets
}
