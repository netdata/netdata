// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// maxProducers bounds the JVMs on one host that Netdata has loaded the agent into.
// JVMs with the launch option do not count, because the user has chosen them.
const maxProducers = 6

// task is one run of the helper for a job.
type task struct {
	reg     *Registration
	process jvm.Process
	work    work
}

func (t *task) loads() bool { return t.work == loading }

func (t *task) request() protocol.Request {
	return protocol.Request{
		Version:   protocol.Version,
		PID:       t.process.PID,
		StartTime: t.process.StartTime,
		UID:       t.process.UID,
		GID:       t.process.GID,
		JAR:       t.process.JAR,
	}
}

// dispatch takes the next task from the queue. It returns nil when there is none or
// nothing may be done.
func (h *Host) dispatch() *task {
	h.tasks.Lock()
	defer h.tasks.Unlock()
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
	for len(h.pending) > 0 {
		p := h.pending[0]
		h.pending = h.pending[1:]
		// The job may have ended or changed since the list, and the limit may be reached.
		t := h.targets[p.ID]
		if t == nil {
			continue
		}
		wanted := h.assess(t).wanted
		if wanted == nothing {
			continue
		}
		next := &task{
			reg:     h.collector(p.Application),
			process: p,
			work:    wanted,
		}
		if next.loads() {
			// The agent starts to export before the helper answers.
			next.reg.ingress.Admit(p.ID.String(), p.Application.Name)
		}
		h.current = next
		next.reg.running.Add(1)
		return next
	}
	return nil
}

// settle ends a task. The marker, not the outcome, tells whether the agent may have
// been loaded. An interrupted task does not count as an attempt, so the next list
// decides from the marker whether the JVM is tried again.
func (h *Host) settle(done *task, outcome protocol.Result, interrupted bool) {
	defer h.report()
	h.tasks.Lock()
	defer h.tasks.Unlock()
	id := done.process.ID
	// Without mu, because the target decides how many threads this reads.
	marked, err := marker.Exists(h.sys.MarkerDir, id)
	agent := jvm.ReadAgent(h.sys.ProcDir, id.PID)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.current = nil
	switch {
	case interrupted:
	case done.loads():
		done.reg.tried[id] = outcome
	default:
		done.reg.checked[id] = outcome
	}
	t := h.targets[id]
	if t != nil {
		t.marked, t.agent = marked || err != nil, agent
	}
	if t == nil || !h.assess(t).collects {
		done.reg.revoke(id.String())
	}
}

// collector returns the job that accepts exports of this application, or nil. The
// caller holds mu.
func (h *Host) collector(app jvm.Application) *Registration {
	if reg := h.registrations[app]; reg != nil && reg.load.collects() {
		return reg
	}
	return nil
}
