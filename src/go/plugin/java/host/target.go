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
	// status is an attachment outcome of the protocol or one of the constants below.
	status string
	detail string
	// mayBeLoaded is set until the attachment is known to have been refused.
	mayBeLoaded bool
	// loadable is set when the JVM belongs in the queue.
	loadable bool
	// collects is set when exports of this JVM may be published.
	collects bool
}

// Progress towards an attachment.
const (
	statusQueued    = "Queued"
	statusDeferred  = "Deferred"
	statusAttaching = "Attaching"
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
		"To monitor the application, set load to runtime in the job."
	detailNeverLoaded = detailNever + " A loaded agent stays until the application restarts."
	detailDeferred    = "Host monitoring limit reached"
	detailUnconfirmed = "Load unconfirmed. No repeat attempt until application restart."
	detailPriorLoad   = "Previous load possible. Restart the application to recover monitoring."
	detailMissing     = "Process missing from the list of Java processes"
	detailAttachOff   = "The Java options of the application disallow a load into the running JVM."
)

// detailCrowded explains missing data when the receiver has refused connections.
var detailCrowded = fmt.Sprintf("Netdata has no free connection for this JVM. "+
	"It receives data from up to %d JVMs of one account and %d of the host.", maxAccountConns, maxReceiverConns)

// assess decides what to show for a JVM and what may happen to it. The caller
// holds mu.
func (h *Host) assess(t *target) assessment {
	a := assessment{
		mayBeLoaded: t.marked || t.agent.Running || t.agent.Refusal == protocol.RefusedFailed || t.ID == h.loading,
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
	case t.AttachDisabled && !a.mayBeLoaded:
		a.status, a.detail = statusUnsupported, detailAttachOff
	default:
		h.assessLoad(&a, t, collector.tried[t.ID])
		a.collects = a.mayBeLoaded
	}
	return a
}

// assessLoad describes the progress of a load that the job wants.
func (h *Host) assessLoad(a *assessment, t *target, attempt protocol.AttachResult) {
	if (t.marked || t.agent.Running) && attempt.Status == protocol.Blocked {
		// Something else has loaded the agent since the refusal.
		attempt = protocol.AttachResult{}
	}
	switch {
	case t.ID == h.loading:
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
		a.status, a.loadable = statusQueued, true
	}
}

// withExport replaces the outcome of an attachment with what the JVM has
// exported since.
func (a assessment) withExport(app ingest.Application) assessment {
	loaded := a.status == protocol.Attached || a.status == protocol.Unknown
	switch {
	case app.Fresh:
		a.status = statusCollecting
	case loaded && !app.LastSeen.IsZero():
		a.status = statusNoFreshData
	case a.status == protocol.Attached:
		a.status = statusWaitingForData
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
	// Refused JVMs will not be attached to again.
	Refused int
	// NotLoaded JVMs have no agent, because the job never loads it.
	NotLoaded int
}

func (j *JVMs) count(a assessment, load Load) {
	loads := load == LoadRuntime
	switch {
	case a.status == statusCollecting:
		j.Collecting++
	case loads && (a.status == statusQueued || a.status == statusDeferred || a.status == statusAttaching):
		j.Waiting++
	case loads && (a.status == statusUnsupported || a.status == protocol.Blocked || !a.mayBeLoaded):
		j.Refused++
	case a.mayBeLoaded:
		j.NoData++
	default:
		j.NotLoaded++
	}
}
