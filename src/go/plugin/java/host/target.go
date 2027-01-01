// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"fmt"
	"time"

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
	// label names the JVM in its charts, see labelJVMs.
	label string
	// option is not read for a JVM that has started with the agent.
	option option
	// listed is when a list had it first.
	listed time.Time
	// successor is set when it has replaced another JVM, see succeeds.
	successor bool
}

// assessment combines the facts about a JVM with the job of its application. The
// Function and the chart show the same assessment.
type assessment struct {
	// status is an outcome of the protocol or one of the constants below.
	status string
	detail string
	// outlook tells what ends the monitoring of a JVM that sends data, if Netdata knows
	// something.
	outlook string
	// ends is set when the next start would not have the agent, whatever the user does
	// about the launch option, or when Netdata could not find that out.
	ends bool
	// mayBeLoaded is set until the attachment is known to have been refused.
	mayBeLoaded bool
	// wanted is what the helper shall do next.
	wanted work
	// collects is set when exports of this JVM may be published.
	collects bool
}

// work is what the helper can do with a JVM.
type work int

const (
	nothing work = iota
	// loading puts the agent into the running JVM.
	loading
	// checking finds out whether the application can start with the launch option.
	checking
)

// Progress towards an agent in the JVM.
const (
	statusQueued    = "Queued"
	statusDeferred  = "Deferred"
	statusAttaching = "Attaching"
	statusChecking  = "Checking"
	// statusNoOption asks the user to add the launch option.
	statusNoOption = "Launch option missing"
	// statusRestart is for an application that gets the option with its next start.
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
	detailNeverLoaded = " The loaded agent stays until the application restarts. " +
		"If the application has the launch option of Netdata, remove it before."
	detailWaiting   = "Netdata loads the agent into one JVM after the other. This one is waiting for its turn."
	detailAttaching = "Netdata loads the agent now. This takes a few seconds."
	detailPriorLoad = "Previous load possible. Restart the application to recover monitoring."
	detailMissing   = "Process missing from the list of Java processes. Netdata lists them again within a minute. " +
		"If this stays, restart the application."
	detailChecking = "Netdata checks whether the application can start with the launch option."
	detailNoData   = "The agent runs, but its first data is missing. It comes a few seconds after a start. " +
		"If not, look for errors of the agent in the output of the application, " +
		"allow the application to connect to 127.0.0.1 on port 338, and restart it."
	detailNoFreshData = "The last data is older than 5 seconds. " +
		"Check that the application responds and that the host has free CPU time."
)

// Netdata loads the agent into a limited number of running JVMs. The launch option has
// no such limit, so the check for it tells what the user can do.
var (
	limitReached = fmt.Sprintf("Netdata loads the agent into up to %d running JVMs of a host, and it has done so. ",
		maxProducers)
	detailDeferred     = limitReached + "Set load to startup in the job to load the agent with the next start instead."
	detailLimitRefused = limitReached + "Loading it with the next start of the application (load: startup) does not work either. "
)

func detailNever(app jvm.Application) string {
	return fmt.Sprintf("The job %s loads no agent and accepts no data (load: never). "+
		"To monitor the application, change load in this job: runtime loads the agent now, to try it. "+
		"startup loads it with each start of the application, to keep it. "+
		"To do this for all applications at once, change load in the service discovery jvm instead. "+
		"Jobs that you have edited keep their own value. "+
		"Both are in Space Settings > Configurations.", app.JobName())
}

// detailCrowded explains missing data when the receiver has refused connections.
var detailCrowded = fmt.Sprintf("Netdata has no free connection for this JVM. "+
	"It receives data from up to %d JVMs of one account and %d of the host.", maxAccountConns, maxReceiverConns)

// assess decides what to show for a JVM and what may happen to it. The caller
// holds mu.
func (h *Host) assess(t *target) assessment { return h.assessFor(t, h.registrations[t.Application]) }

// assessFor assesses a JVM as if its application had this job, or none.
func (h *Host) assessFor(t *target, reg *Registration) assessment {
	// A check is only for the job that has asked. A load is for all.
	busy := h.current != nil && h.current.process.ID == t.ID && (h.current.loads() || h.current.reg == reg)
	a := assessment{
		mayBeLoaded: t.marked || t.agent.Running || t.agent.Refusal == protocol.RefusedFailed ||
			busy && h.current.loads(),
	}
	starting := t.Reason == jvm.ReasonStarting
	switch {
	case t.missing:
		a.status, a.detail = statusUnverified, detailMissing
		a.collects = reg != nil && reg.load.collects()
	case !t.Eligible && !starting:
		a.status, a.detail = statusUnsupported, t.Reason
	case reg == nil:
		a.status = statusNotMonitored
	case !reg.load.collects():
		a.status, a.detail = statusNotMonitored, detailNever(t.Application)
		if a.mayBeLoaded {
			a.detail += detailNeverLoaded
		}
	case t.agent.Refusal != "" && !t.marked:
		// A load into the running JVM would find the same reason.
		a.status, a.detail = protocol.Blocked, protocol.RefusalDetail(t.agent.Refusal)
	case starting && !a.mayBeLoaded:
		a.status, a.detail = statusQueued, t.Reason
	case reg.load == LoadStartup && !a.mayBeLoaded:
		h.assessStart(&a, t, reg, busy)
	case t.AttachDisabled && !a.mayBeLoaded:
		a.status, a.detail = statusUnsupported, protocol.RefusalDetail(protocol.RefusedAttach)
	default:
		h.assessLoad(&a, t, reg, busy)
		a.collects = a.mayBeLoaded
		if reg.load == LoadStartup && t.marked {
			h.assessRestart(&a, t, reg, busy)
		}
	}
	return a
}

// assessCheck tells what the check for the launch option has found. It returns false
// when the application could have the option.
func (a *assessment) assessCheck(result protocol.Result, busy bool) bool {
	switch {
	case result.Status == protocol.Ready:
		return false
	case result.Status != "":
		a.status, a.detail = result.Status, result.Detail
	default:
		a.status, a.detail = statusChecking, detailChecking
		if !busy {
			a.wanted = checking
		}
	}
	return true
}

// assessRestart looks ahead for a JVM that has the agent from a load while it ran. The
// job loads nothing, so the next start needs the launch option. The caller holds mu.
func (h *Host) assessRestart(a *assessment, t *target, reg *Registration, busy bool) {
	var next assessment
	h.assessStart(&next, t, reg, busy)
	a.wanted = next.wanted
	switch next.status {
	case statusChecking, statusRestart:
		// The check is still to come, or the next start has the option.
	case statusNoOption:
		a.outlook = next.detail
	case protocol.Unknown:
		a.outlook, a.ends = detailLastRun+next.detail, true
		if t.option == laterOption && !h.shared[t.Unit] {
			a.outlook = detailUnverifiedOption + next.detail
		}
	default:
		a.outlook = detailLastRun + "The application cannot have the launch option as it is. " + next.detail
		a.ends = true
	}
}

// assessStart describes the next start of a JVM with the launch option. The caller
// holds mu.
func (h *Host) assessStart(a *assessment, t *target, reg *Registration, busy bool) {
	if a.assessCheck(reg.checked[t.ID], busy) {
		return
	}
	shared := h.shared[t.Unit]
	if t.Unit != "" && !shared {
		if a.status, a.detail = h.obstacle(t, reg); a.status != "" {
			return
		}
	}
	a.status, a.detail = statusNoOption, launchInstructions(t.Process, shared, t.marked, t.option)
	if t.option == laterOption && !shared {
		a.status = statusRestart
	}
}

// obstacle returns a status if another JVM stands against the option for the unit of t.
// It would reach that JVM, too, and it might not start then. The caller holds mu.
func (h *Host) obstacle(t *target, reg *Registration) (status, detail string) {
	for _, other := range h.replicas[t.Application] {
		outcome := reg.checked[other.ID].Status
		switch {
		case other.Unit != t.Unit:
		case !other.marked && other.agent != (jvm.Agent{}):
			// It has started with the launch option.
		case other.Reason == jvm.ReasonStarting, other.Eligible && outcome == "":
			// A refusal of the next one matters more.
			status, detail = statusChecking, otherUnchecked(other.PID)
		case !other.Eligible, outcome != protocol.Ready:
			return protocol.Blocked, otherRefused(other.PID)
		}
	}
	return status, detail
}

// assessLoad describes a JVM that has the agent or shall get it now.
func (h *Host) assessLoad(a *assessment, t *target, reg *Registration, busy bool) {
	attempt := reg.tried[t.ID]
	switch {
	case attempt.Status == protocol.Blocked && (t.marked || t.agent.Running):
		// Something else has loaded the agent since then.
		attempt = protocol.Result{}
	case attempt.Status == protocol.Unknown && t.agent.Running:
		// The load took longer than the helper has waited.
		attempt = protocol.Result{}
	}
	switch {
	case busy && h.current.loads():
		a.status, a.detail = statusAttaching, detailAttaching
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
		if !a.assessCheck(reg.checked[t.ID], busy) {
			break
		}
		if a.status == statusChecking || a.status == protocol.Unknown {
			a.status, a.detail = statusDeferred, limitReached+a.detail
		} else {
			a.detail = detailLimitRefused + a.detail
		}
	default:
		a.status, a.detail, a.wanted = statusQueued, detailWaiting, loading
	}
}

// withExport replaces the outcome of an attachment with what the JVM has
// exported since.
func (a assessment) withExport(app ingest.Application) assessment {
	switch {
	case app.Fresh:
		a.status, a.detail = statusCollecting, a.outlook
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
	// NotLoaded JVMs have no agent, because the application has to restart with the
	// launch option.
	NotLoaded int
}

func (j *JVMs) count(a assessment, load Load) {
	switch {
	case a.status == statusCollecting:
		j.Collecting++
	case load == LoadRuntime && (a.status == statusQueued || a.status == statusDeferred || a.status == statusAttaching):
		j.Waiting++
	case a.status == statusQueued || a.status == statusChecking || a.status == statusNoOption || a.status == statusRestart:
		j.NotLoaded++
	case a.status == statusUnsupported || a.status == protocol.Blocked || !a.mayBeLoaded:
		j.Refused++
	default:
		j.NoData++
	}
}
