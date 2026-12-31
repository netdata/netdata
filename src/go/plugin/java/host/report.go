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

// report logs once for each JVM of a job that it has the agent, and before that at most
// once why not.
func (h *Host) report() {
	type line struct {
		job, text string
		warning   bool
	}
	var lines []line
	h.mu.Lock()
	for id, t := range h.targets {
		reg := h.collector(t.Application)
		if reg == nil || reg.reported[id] == protocol.Attached || t.Age < jvm.StartupAge ||
			h.current != nil && h.current.process.ID == id {
			continue
		}
		a := h.assess(t)
		if a.status != protocol.Attached && reg.reported[id] != "" {
			continue
		}
		l := line{
			job: t.Application.JobName(),
		}
		l.text, l.warning = reg.event(t, a)
		if l.text == "" {
			continue
		}
		l.text = fmt.Sprintf("%s, process %d: %s", l.job, t.PID, l.text)
		lines = append(lines, l)
		reg.reported[id] = a.status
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

// event describes what the log should have about a JVM, or nothing for now. The caller
// holds mu.
func (reg *Registration) event(t *target, a assessment) (text string, warning bool) {
	const ended = "monitoring has ended, because the application has restarted without the agent. "
	switch a.status {
	case protocol.Attached:
		reg.succeeds(t.StartTime)
		if tried := reg.tried[t.ID].Status; tried == protocol.Attached || tried == protocol.Unknown {
			return "Netdata has loaded the agent", false
		}
		return "the application has the agent", false
	case protocol.Blocked, protocol.Unknown, statusUnsupported:
		if reg.succeeds(t.StartTime) {
			return ended + a.detail, true
		}
		return a.detail, true
	case statusNoOption, statusRestart, statusDeferred:
		if t.Age >= agentDelay && reg.succeeds(t.StartTime) {
			// The instructions have several lines.
			return ended + "The table Java applications in Netdata shows what to do.", true
		}
	}
	return "", false
}
