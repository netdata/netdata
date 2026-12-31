// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// agentDelay is longer than the launch option needs, also on a busy host. A JVM without
// the agent will not get it by itself after that.
const agentDelay = time.Minute

// maxReports limits the lines of one job in an hour. An application that keeps
// restarting would fill the log.
const maxReports = 20

// report logs what is new about the JVMs of the jobs.
func (h *Host) report() {
	type line struct {
		job, text string
		warning   bool
	}
	var lines []line
	now := h.sys.Now()
	h.mu.Lock()
	for id, t := range h.targets {
		reg := h.collector(t.Application)
		if reg == nil || t.Age < jvm.StartupAge || h.current != nil && h.current.process.ID == id {
			continue
		}
		text, warning := reg.event(t, h.assess(t), now)
		if text == "" {
			continue
		}
		job := t.Application.JobName()
		lines = append(lines, line{
			job:     job,
			text:    fmt.Sprintf("%s, process %d: %s", job, t.PID, text),
			warning: warning,
		})
	}
	h.mu.Unlock()
	// Writing can take long, so nothing may wait for it.
	for _, l := range lines {
		// A warning still comes after many other lines.
		log := h.log.Limit(fmt.Sprintf("%s warning=%t", l.job, l.warning), maxReports, time.Hour)
		if l.warning {
			log.Warning(l.text)
		} else {
			log.Info(l.text)
		}
	}
}

// event returns what the log should have about a JVM now, or nothing. It tells once that
// the JVM has the agent. Before that, it tells at most once why not, and once that the
// monitoring has ended. The caller holds mu.
func (reg *Registration) event(t *target, a assessment, now time.Time) (text string, warning bool) {
	const ended = "monitoring has ended, because the application has restarted without the agent. "
	before := reg.reported[t.ID]
	if a.status == protocol.Attached || before == protocol.Attached {
		reg.succeeds(t, now)
	}
	if before == protocol.Attached {
		return "", false
	}
	switch a.status {
	case protocol.Attached:
		text = "the application has the agent"
		if tried := reg.tried[t.ID].Status; tried == protocol.Attached || tried == protocol.Unknown {
			text = "Netdata has loaded the agent"
		}
	case protocol.Blocked, protocol.Unknown, statusUnsupported:
		warning = true
		if reg.succeeds(t, now) {
			text = ended + a.detail
		} else if before == "" {
			text = a.detail
		}
	case statusNoOption, statusRestart, statusDeferred:
		if t.Age >= agentDelay && reg.succeeds(t, now) {
			// The instructions have several lines.
			text, warning = ended+"The table Java applications in Netdata shows what to do.", true
		}
	}
	if text != "" {
		reg.reported[t.ID] = a.status
	}
	return text, warning
}
