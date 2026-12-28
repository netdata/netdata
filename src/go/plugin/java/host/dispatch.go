// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// maxProducers bounds the JVMs on one host that are or may be instrumented.
const maxProducers = 6

// load is one attachment for a job.
type load struct {
	reg     *Registration
	process jvm.Process
}

func (l *load) request() protocol.AttachRequest {
	return protocol.AttachRequest{
		Version:   protocol.Version,
		PID:       l.process.PID,
		StartTime: l.process.StartTime,
		UID:       l.process.UID,
		GID:       l.process.GID,
		JAR:       l.process.JAR,
	}
}

// dispatch takes the next load from the queue. It returns nil when there is none
// or nothing may be loaded.
func (h *Host) dispatch() *load {
	h.loads.Lock()
	defer h.loads.Unlock()
	if len(h.pending) == 0 {
		return nil
	}
	marked, err := marker.Living(h.sys.ProcDir, h.sys.MarkerDir)
	if err != nil {
		h.pending = nil
		h.setListError(err)
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.full = len(marked) >= maxProducers
	if h.full {
		h.pending = nil
		return nil
	}
	for len(h.pending) > 0 {
		p := h.pending[0]
		h.pending = h.pending[1:]
		// The job may have ended or changed since the list.
		reg := h.loader(p.Application)
		if reg == nil {
			continue
		}
		h.loading = p.ID
		reg.attaching.Add(1)
		// The agent starts to export before the helper answers.
		reg.ingress.Admit(p.ID.String(), p.Application.Name)
		return &load{
			reg:     reg,
			process: p,
		}
	}
	return nil
}

// settle ends a load. The marker, not the outcome, tells whether the agent may
// have been loaded. An interrupted load does not count as an attempt, so the next
// list decides from the marker whether the JVM is attached to again.
func (h *Host) settle(l *load, outcome protocol.AttachResult, interrupted bool) {
	h.loads.Lock()
	defer h.loads.Unlock()
	id := l.process.ID
	// Without mu, because the target decides how many threads this reads.
	marked, err := marker.Exists(h.sys.MarkerDir, id)
	agent := jvm.ReadAgent(h.sys.ProcDir, id.PID)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loading = procfs.ID{}
	if !interrupted {
		l.reg.tried[id] = outcome
	}
	t := h.targets[id]
	if t != nil {
		t.marked, t.agent = marked || err != nil, agent
	}
	if t == nil || !h.assess(t).collects {
		l.reg.revoke(id.String())
	}
}

// loader returns the job that loads the agent into this application, or nil. The
// caller holds mu.
func (h *Host) loader(app jvm.Application) *Registration {
	if reg := h.registrations[app]; reg != nil && reg.load == LoadRuntime {
		return reg
	}
	return nil
}

// collector returns the job that accepts exports of this application, or nil. The
// caller holds mu.
func (h *Host) collector(app jvm.Application) *Registration {
	if reg := h.registrations[app]; reg != nil && reg.load.collects() {
		return reg
	}
	return nil
}
