// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// maxProducers bounds the JVMs on one host that are or may be instrumented.
const maxProducers = 6

// dispatch returns a request for the first pending JVM, or nil when there is none
// or nothing may be loaded.
func (reg *Registration) dispatch() *protocol.AttachRequest {
	h := reg.host
	h.loads.Lock()
	defer h.loads.Unlock()
	pending := reg.pending
	reg.pending = nil
	if len(pending) == 0 {
		return nil
	}
	marked, err := marker.Living(h.sys.ProcDir, h.sys.MarkerDir)
	if err != nil {
		h.setListError(err)
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(marked) >= maxProducers {
		for _, p := range pending {
			h.targets[p.ID] = targetState{
				Process: p,
				Status:  statusDeferred,
				Detail:  detailDeferred,
			}
		}
		return nil
	}
	p := pending[0]
	reg.pending = pending[1:]
	attempt := protocol.AttachResult{
		Status: statusAttaching,
		Detail: detailUnconfirmed,
	}
	reg.tried[p.ID] = attempt
	h.targets[p.ID] = h.describe(reg, p, false, attempt)
	// The agent starts to export before the helper answers.
	reg.ingress.Admit(p.ID.String(), p.Application)
	return &protocol.AttachRequest{
		Version:     protocol.Version,
		PID:         p.PID,
		StartTime:   p.StartTime,
		UID:         p.UID,
		GID:         p.GID,
		Application: p.Application,
	}
}

// settle records the outcome of an attachment. The marker, not the outcome,
// tells whether the agent may have been loaded.
func (reg *Registration) settle(id procfs.ID, outcome protocol.AttachResult) {
	h := reg.host
	h.loads.Lock()
	defer h.loads.Unlock()
	reg.tried[id] = outcome
	marked, err := marker.Exists(h.sys.MarkerDir, id)
	marked = marked || err != nil
	h.mu.Lock()
	t, ok := h.targets[id]
	h.mu.Unlock()
	if !ok {
		return
	}
	if t.Status == statusAttaching {
		// Without the lock, because the target decides how many threads this reads.
		t = h.describe(reg, t.Process, marked, outcome)
	} else {
		// A list has replaced the attaching status in the meantime.
		t.MayBeLoaded = marked || outcome.Status == protocol.Attached
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.targets[id] = t
	if !t.collectable() {
		reg.revoke(id.String())
	}
}

// forget drops an attachment that ended with the receiver. The next list decides
// from the marker whether the JVM is attached to again.
func (reg *Registration) forget(id procfs.ID) {
	reg.host.loads.Lock()
	defer reg.host.loads.Unlock()
	delete(reg.tried, id)
}
