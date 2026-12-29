// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// target is what the host shows about one JVM, whatever the jobs say.
type target struct {
	jvm.Process
	// marked is set when the agent may have been loaded.
	marked bool
	agent  jvm.Agent
	// missing is set for a marked process that the list does not contain.
	missing bool
}

// assessment combines the facts about a JVM with the job of its application. The
// Function and the chart show the same assessment.
type assessment struct {
	// status is an outcome of the protocol or one of the constants below.
	status string
	detail string
	// mayBeLoaded is set until the attachment is known to have been refused.
	mayBeLoaded bool
	// wanted is set when the JVM belongs in the queue of the helper.
	wanted bool
	// collects is set when exports of this JVM may be published.
	collects bool
}

// Progress towards an agent in the JVM.
const (
	statusQueued    = "Queued"
	statusDeferred  = "Deferred"
	statusAttaching = "Attaching"
	statusChecking  = "Checking"
	// statusRestart asks the user to add the launch option.
	statusRestart = "Restart required"
)

// Reasons not to monitor a JVM.
const (
	statusNotMonitored = "Not monitored"
	statusUnsupported  = "Unsupported"
	statusUnverified   = "Unverified"
)

// Export activity of a JVM that may be loaded.
const (
	statusCollecting     = "Collecting"
	statusNoFreshData    = "No fresh data"
	statusWaitingForData = "Waiting for data"
)

const (
	detailNever = "The job loads no agent and accepts no data (load: never). " +
		"To monitor the application, set load to startup or runtime in the job."
	detailNeverLoaded = detailNever + " The loaded agent stays until the application restarts. " +
		"If the application has the launch option of Netdata, remove it before."
	detailUnconfirmed = "Load unconfirmed. No repeat attempt until application restart."
	detailPriorLoad   = "Previous load possible. Restart the application to recover monitoring."
	detailMissing     = "Process missing from the list of Java processes. Netdata lists them again within a minute. " +
		"If this stays, restart the application."
	detailChecking = "Netdata checks whether the application can start with the launch option."
	// The launch option reaches every JVM that starts in the same way.
	detailCheckingOthers = "Netdata first checks the other running JVMs of this application, " +
		"because the launch option would reach them, too. It checks a JVM when it has been running for 10 seconds."
	detailAttachOff = "The Java options of the application disallow a load into the running JVM. " +
		"Set load to startup in the job to load the agent with the next start."
	detailNoData = "The agent runs, but its first data is missing. It comes a few seconds after a start. " +
		"If not, look for errors of the agent in the output of the application, " +
		"allow the application to connect to 127.0.0.1 on port 338, and restart it."
	detailNoFreshData = "The last data is older than 5 seconds. " +
		"Check that the application responds and that the host has free CPU time."
)

var detailDeferred = fmt.Sprintf("Host monitoring limit reached. Netdata loads the agent into up to %d running JVMs. "+
	"Set load to startup in the job to load the agent with the next start instead.", maxProducers)

// detailCrowded explains missing data when the receiver has refused connections.
var detailCrowded = fmt.Sprintf("Netdata has no free connection for this JVM. "+
	"It receives data from up to %d JVMs of one account and %d of the host.", maxAccountConns, maxReceiverConns)

// assess decides what to show for a JVM and what may happen to it. The caller
// holds mu.
func (h *Host) assess(t *target) assessment {
	busy := h.current != nil && h.current.process.ID == t.ID
	a := assessment{
		mayBeLoaded: t.marked || t.agent.Running || t.agent.Refusal == protocol.RefusedFailed ||
			busy && h.current.loads(),
	}
	reg, collector := h.registrations[t.Application], h.collector(t.Application)
	starting := t.Reason == jvm.ReasonStarting
	switch {
	case t.missing:
		a.status, a.detail = statusUnverified, detailMissing
		a.collects = collector != nil
	case !t.Eligible && !starting:
		a.status, a.detail = statusUnsupported, t.Reason
	case reg == nil:
		a.status = statusNotMonitored
	case collector == nil:
		a.status, a.detail = statusNotMonitored, detailNever
		if a.mayBeLoaded {
			a.detail = detailNeverLoaded
		}
	case t.agent.Refusal != "" && !t.marked:
		// A load into the running JVM would find the same reason.
		a.status, a.detail = protocol.Blocked, protocol.RefusalDetail(t.agent.Refusal)
	case starting && !a.mayBeLoaded:
		a.status, a.detail = statusQueued, t.Reason
	case collector.load == LoadStartup && !a.mayBeLoaded:
		h.assessCheck(&a, t, collector, busy)
	case t.AttachDisabled && !a.mayBeLoaded:
		a.status, a.detail = statusUnsupported, detailAttachOff
	default:
		var attempt protocol.Result
		if collector.load == LoadRuntime {
			attempt = collector.tried[t.ID]
		}
		h.assessLoad(&a, t, attempt, busy)
		a.collects = a.mayBeLoaded
	}
	return a
}

// assessCheck describes a JVM without the agent when the job waits for a restart
// with the launch option. The caller holds mu.
func (h *Host) assessCheck(a *assessment, t *target, reg *Registration, busy bool) {
	attempt := reg.tried[t.ID]
	switch {
	case busy || attempt.Status == "":
		a.status, a.detail, a.wanted = statusChecking, detailChecking, !busy
		return
	case attempt.Status != protocol.Ready:
		a.status, a.detail = attempt.Status, attempt.Detail
		return
	}
	switch obstacle, known := h.obstacle(t, reg); {
	case obstacle != nil && obstacle.marked:
		a.status, a.detail = protocol.Blocked, otherLoaded(obstacle.PID)
	case obstacle != nil:
		a.status, a.detail = protocol.Blocked, otherRefused(obstacle.PID)
	case !known:
		a.status, a.detail = statusChecking, detailCheckingOthers
	default:
		a.status, a.detail = statusRestart, launchInstructions(t.Unit, h.shared[t.Unit])
	}
}

// obstacle looks for a JVM that may start in the same way as t, but might not start
// with the launch option. known is unset while the check of one of them is missing.
// The caller holds mu.
func (h *Host) obstacle(t *target, reg *Registration) (obstacle *target, known bool) {
	known = true
	for _, other := range h.replicas[t.Application] {
		outcome := reg.tried[other.ID].Status
		switch {
		case other.Unit != t.Unit:
		case other.marked:
			// The check refuses every JVM with an agent.
			return other, true
		case other.agent != (jvm.Agent{}):
			// It has started with the launch option.
		case other.Reason == jvm.ReasonStarting, other.Eligible && outcome == "":
			known = false
		case !other.Eligible, outcome != protocol.Ready:
			return other, true
		}
	}
	return nil, known
}

// assessLoad describes a JVM that has the agent or shall get it now.
func (h *Host) assessLoad(a *assessment, t *target, attempt protocol.Result, busy bool) {
	if (t.marked || t.agent.Running) && attempt.Status == protocol.Blocked {
		// Something else has loaded the agent since then.
		attempt = protocol.Result{}
	}
	switch {
	case busy && h.current.loads():
		a.status, a.detail = statusAttaching, detailUnconfirmed
	case attempt.Status == protocol.Attached && !a.mayBeLoaded:
		// Somebody removed the marker, and the agent has no thread.
		a.status, a.detail, a.mayBeLoaded = protocol.Unknown, detailPriorLoad, true
	case attempt.Status != "":
		a.status, a.detail = attempt.Status, attempt.Detail
	case t.agent.Running:
		a.status = protocol.Attached
	case t.marked:
		// An earlier version loaded the agent, or the load never finished.
		a.status, a.detail = protocol.Unknown, detailPriorLoad
	case h.full:
		a.status, a.detail = statusDeferred, detailDeferred
	default:
		a.status, a.wanted = statusQueued, true
	}
}

// withExport replaces the outcome of an attachment with what the JVM has
// exported since.
func (a assessment) withExport(app ingest.Application) assessment {
	switch {
	case app.Fresh:
		a.status = statusCollecting
	case a.status == protocol.Attached && app.LastSeen.IsZero():
		a.status, a.detail = statusWaitingForData, detailNoData
	case a.status == protocol.Attached:
		a.status, a.detail = statusNoFreshData, detailNoFreshData
	case a.status == protocol.Unknown && !app.LastSeen.IsZero():
		a.status = statusNoFreshData
	}
	return a
}

// JVMs counts each JVM of one application in exactly one state.
type JVMs struct {
	// Collecting JVMs have sent accepted exports in the last seconds.
	Collecting int
	// NoData JVMs have or may have the agent.
	NoData int
	// Waiting JVMs will be attached to.
	Waiting int
	// Refused JVMs were checked and cannot have the agent as they are.
	Refused int
	// NotLoaded JVMs have no agent, because the job never loads it or the application
	// has to restart with the launch option.
	NotLoaded int
}

func (j *JVMs) count(a assessment, load Load) {
	switch {
	case a.status == statusCollecting:
		j.Collecting++
	case load == LoadRuntime && (a.status == statusQueued || a.status == statusDeferred || a.status == statusAttaching):
		j.Waiting++
	case a.status == statusQueued || a.status == statusChecking || a.status == statusRestart:
		j.NotLoaded++
	case load.collects() && (a.status == statusUnsupported || a.status == protocol.Blocked || !a.mayBeLoaded):
		j.Refused++
	case a.mayBeLoaded:
		j.NoData++
	default:
		j.NotLoaded++
	}
}
