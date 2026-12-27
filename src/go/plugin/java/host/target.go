// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// targetState is what the applications Function shows for one JVM.
type targetState struct {
	jvm.Process
	// Status is an attachment outcome of the protocol or one of the constants below.
	Status string
	Detail string
	// MayBeLoaded is set until the attachment is known to have been refused.
	MayBeLoaded bool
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
	statusExcluded     = "Excluded"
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
	detailNoJob       = "The Java job is off or not running"
	detailDeferred    = "Host monitoring limit reached"
	detailUnconfirmed = "Load unconfirmed. No repeat attempt until application restart."
	detailExcluded    = "Not selected by the include setting"
	detailPriorLoad   = "Previous load possible. Restart the application to recover monitoring."
	detailMissing     = "Process missing from the list of Java processes"
)

// collectable reports whether exports of this JVM may be published.
func (t targetState) collectable() bool {
	return t.MayBeLoaded && t.Status != statusExcluded && t.Status != statusUnsupported
}

// unmonitored describes a JVM while there is no registration.
func unmonitored(p jvm.Process, mayBeLoaded bool) targetState {
	t := targetState{
		Process:     p,
		Status:      statusNotMonitored,
		Detail:      detailNoJob,
		MayBeLoaded: mayBeLoaded,
	}
	if p.Reason != "" {
		t.Status, t.Detail = statusUnsupported, p.Reason
	}
	return t
}

// setListError reports a changed cause once.
func (h *Host) setListError(err error) {
	h.mu.Lock()
	previous := h.listErr
	h.listErr = err
	h.mu.Unlock()
	if err != nil && (previous == nil || previous.Error() != err.Error()) {
		h.log.Warningf("Java applications are not listed and no agent is loaded: %v", err)
	}
}
