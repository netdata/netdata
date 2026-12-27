// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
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
	statusExcluded    = "Excluded"
	statusUnsupported = "Unsupported"
	statusUnverified  = "Unverified"
)

// Export activity of a JVM that may be loaded.
const (
	statusCollecting     = "Collecting"
	statusNoFreshData    = "No fresh data"
	statusWaitingForData = "Waiting for data"
)

const (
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

// setListError reports a changed cause once.
func (c *Collector) setListError(err error) {
	c.mu.Lock()
	previous := c.listErr
	c.listErr = err
	c.mu.Unlock()
	if err != nil && (previous == nil || previous.Error() != err.Error()) {
		c.Warningf("Java applications are not listed and no agent is loaded: %v", err)
	}
}

// revoke refuses further exports and forgets what the JVM has reported. The
// caller holds mu.
func (c *Collector) revoke(id procfs.ID) {
	instance := id.String()
	c.ingress.Remove(instance)
	delete(c.metrics.observed, instance)
}

// release revokes every JVM and clears the displayed state when the job stops.
func (c *Collector) release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, instance := range c.ingress.Instances() {
		c.ingress.Remove(instance)
	}
	clear(c.metrics.observed)
	clear(c.targets)
	c.listErr = nil
}
