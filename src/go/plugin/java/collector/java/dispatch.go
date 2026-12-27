// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// maxProducers bounds the JVMs on one host that are or may be instrumented.
const maxProducers = 6

// dispatch returns a request for the first pending JVM and the JVMs that remain.
// Nothing is loaded when the markers cannot be read.
func (c *Collector) dispatch(tried attempts, pending []jvm.Process) (*protocol.AttachRequest, []jvm.Process) {
	if len(pending) == 0 {
		return nil, nil
	}
	marked, err := marker.Living(c.procDir, c.markerDir)
	if err != nil {
		c.setListError(err)
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(marked) >= maxProducers {
		for _, p := range pending {
			c.targets[p.ID] = targetState{
				Process: p,
				Status:  statusDeferred,
				Detail:  detailDeferred,
			}
		}
		return nil, nil
	}
	p := pending[0]
	attempt := protocol.AttachResult{
		Status: statusAttaching,
		Detail: detailUnconfirmed,
	}
	tried[p.ID] = attempt
	c.targets[p.ID] = c.describe(p, false, attempt)
	// The agent starts to export before the helper answers.
	c.ingress.Admit(p.ID.String(), p.Application)
	return &protocol.AttachRequest{
		Version:     protocol.Version,
		PID:         p.PID,
		StartTime:   p.StartTime,
		UID:         p.UID,
		GID:         p.GID,
		Application: p.Application,
	}, pending[1:]
}

// settle records the outcome of an attachment. The marker, not the outcome,
// tells whether the agent may have been loaded.
func (c *Collector) settle(tried attempts, id procfs.ID, outcome protocol.AttachResult) {
	tried[id] = outcome
	marked, err := marker.Exists(c.markerDir, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.targets[id]
	if !ok {
		return
	}
	marked = marked || err != nil
	// A list may have replaced the attaching status in the meantime.
	if t.Status == statusAttaching {
		t = c.describe(t.Process, marked, outcome)
	}
	t.MayBeLoaded = marked
	c.targets[id] = t
	if !t.collectable() {
		c.revoke(id)
	}
}
