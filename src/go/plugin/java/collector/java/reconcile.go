// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// scanIndex tracks which JVMs a scan accounts for.
type scanIndex struct {
	// known holds the instances to keep displaying.
	known map[string]bool
	// newestStart is the latest start time seen for each PID. The helper may see
	// a replacement JVM even when the plugin cannot read /proc/PID/stat.
	newestStart map[int]uint64
}

func indexScan(found []protocol.Process, bootID string) (scanIndex, error) {
	scan := scanIndex{
		known:       make(map[string]bool, len(found)),
		newestStart: make(map[int]uint64, len(found)),
	}
	for _, p := range found {
		if p.BootID != bootID || p.PID <= 0 || p.StartTime == 0 || scan.known[p.Instance()] {
			return scanIndex{}, errors.New("inconsistent Java discovery")
		}
		scan.known[p.Instance()] = true
		// A marker alone is not a current process observation.
		if p.Application != "" {
			scan.newestStart[p.PID] = max(scan.newestStart[p.PID], p.StartTime)
		}
	}
	return scan, nil
}

// replaced reports whether the scan saw a newer process under the same PID.
func (s scanIndex) replaced(p protocol.Process) bool { return s.newestStart[p.PID] > p.StartTime }

// reconcile applies one scan to the journal, the admissions and the displayed
// state. It returns the JVMs that can be attached to. An in-flight attempt keeps
// its record until the helper answers.
func (c *Collector) reconcile(j *journal, found []protocol.Process, inFlight string) ([]protocol.Process, error) {
	scan, err := indexScan(found, j.state.BootID)
	if err != nil {
		return nil, err
	}
	changed := false
	var pending []protocol.Process
	for _, p := range found {
		if scan.replaced(p) {
			// Leave the attempt of the older process, if any, to retireMissing.
			delete(scan.known, p.Instance())
			continue
		}
		target, recovered := c.observe(j, p, inFlight)
		changed = changed || recovered
		c.setTarget(target)
		if target.Status == statusQueued {
			pending = append(pending, target.Process)
		}
	}
	if c.retireMissing(j, scan, inFlight) {
		changed = true
	}
	c.dropTargetsExcept(scan.known)
	if changed {
		return pending, j.save()
	}
	return pending, nil
}

// observe decides what to show for a discovered JVM and keeps its admission in
// step. It also reports whether the journal gained evidence that must be saved.
func (c *Collector) observe(j *journal, p protocol.Process, inFlight string) (target targetState, recovered bool) {
	instance := p.Instance()
	markerOnly := p.PriorLoad && p.Application == ""
	if p.PriorLoad {
		p, recovered = j.recoverPriorLoad(p)
	}
	a, exists := j.state.Attempts[instance]
	target = targetState{
		Process:     p,
		MayBeLoaded: exists && a.mayBeLoaded(),
	}
	switch {
	case !c.allows(p.UID):
		target.Status, target.Detail = statusExcluded, detailExcluded
		c.revoke(instance)
	case markerOnly:
		target.Status, target.Detail = statusUnverified, detailMissing
	case !p.Eligible || p.UID == 0 || p.GID == 0:
		target.Status, target.Detail = statusUnsupported, p.Reason
		c.revoke(instance)
	case !exists:
		target.Status = statusQueued
	case a.Process.PriorLoad:
		target.Status, target.Detail = a.Status, detailPriorLoad
	case !sameTarget(p, a.Process):
		target.Status, target.Detail = statusChanged, detailChanged
		c.revoke(instance)
	default:
		target.Status, target.Detail = a.Status, a.Detail
		if instance == inFlight {
			target.Status = statusAttaching
		}
		c.restore(a)
	}
	return target, recovered
}

func sameTarget(a, b protocol.Process) bool {
	return a.Instance() == b.Instance() && a.UID == b.UID && a.GID == b.GID && a.Application == b.Application
}

// recoverPriorLoad completes a discovered process with what the journal knows,
// and the journal with what the boot marker proves. A marker can be the only
// evidence left after the journal is lost. It returns the process to display and
// whether the journal gained an attempt.
func (j *journal) recoverPriorLoad(p protocol.Process) (protocol.Process, bool) {
	instance := p.Instance()
	a, exists := j.state.Attempts[instance]
	if p.Application == "" {
		// A partial scan must not revoke a validated producer.
		if exists {
			p = a.Process
			p.PriorLoad = true
		} else {
			p.Application = protocol.UnnamedApplication
		}
	}
	// A refusal applies only to this journal. Another installation may
	// subsequently have loaded the same JVM. A marker proves possible
	// cost but never grants admission.
	if exists && a.mayBeLoaded() {
		return p, false
	}
	j.state.Attempts[instance] = attempt{
		// Store only the information needed to identify a residual JVM.
		Process: protocol.Process{
			BootID:      p.BootID,
			PID:         p.PID,
			StartTime:   p.StartTime,
			UID:         p.UID,
			Application: p.Application,
			PriorLoad:   true,
		},
		Status: protocol.Unknown,
	}
	return p, true
}

// retireMissing drops attempts whose JVM has exited and reports whether the
// journal changed. A missing JVM may still be running. Preserve its admission
// until exit or PID reuse is confirmed, and never retire an in-flight attempt.
func (c *Collector) retireMissing(j *journal, scan scanIndex, inFlight string) bool {
	changed := false
	for instance, a := range j.state.Attempts {
		if scan.known[instance] {
			continue
		}
		if instance != inFlight && (scan.replaced(a.Process) || processGone(c.runtime.ProcDir, a.Process)) {
			c.revoke(instance)
			delete(j.state.Attempts, instance)
			changed = true
			continue
		}
		if !c.allows(a.Process.UID) {
			c.revoke(instance)
		}
		c.setTarget(targetState{
			Process:     a.Process,
			Status:      statusUnverified,
			Detail:      detailMissing,
			MayBeLoaded: a.mayBeLoaded(),
		})
		scan.known[instance] = true
	}
	return changed
}
