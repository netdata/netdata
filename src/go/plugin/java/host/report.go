// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// report logs each JVM of a job once: that it has the agent, or why not.
func (h *Host) report() {
	var loaded, refused []string
	h.mu.Lock()
	for id, t := range h.targets {
		reg := h.collector(t.Application)
		if reg == nil {
			continue
		}
		// An application that keeps failing right after its start would fill the log.
		if _, ok := reg.reported[id]; ok || t.Age < jvm.StartupAge {
			continue
		}
		a := h.assess(t)
		line := fmt.Sprintf("%s, process %d: ", t.Application.JobName(), t.PID)
		switch {
		case h.current != nil && h.current.process.ID == id:
			continue
		case a.status == protocol.Attached:
			loaded = append(loaded, line+"the agent is loaded")
		case a.status == protocol.Blocked, a.status == protocol.Unknown, a.status == statusUnsupported:
			refused = append(refused, line+a.detail)
		default:
			continue
		}
		reg.reported[id] = struct{}{}
	}
	h.mu.Unlock()
	// Writing can take long, so nothing may wait for it.
	for _, line := range loaded {
		h.log.Info(line)
	}
	for _, line := range refused {
		h.log.Warning(line)
	}
}
