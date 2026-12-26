// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// targetState is what the applications Function shows for one JVM.
type targetState struct {
	protocol.Process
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
	statusChanged     = "Changed"
	statusUnverified  = "Unverified"
)

// Export activity of a JVM that may be loaded.
const (
	statusCollecting     = "Collecting"
	statusNoFreshData    = "No fresh data"
	statusWaitingForData = "Waiting for data"
)

const (
	detailDeferred             = "Host monitoring limit reached"
	detailUnconfirmed          = "Load unconfirmed. No repeat attempt until application restart."
	detailExcluded             = "Service account excluded by job configuration"
	detailChanged              = "Process credentials or application changed"
	detailPriorLoad            = "Previous load possible. Restart the application to recover monitoring."
	detailMissing              = "Process missing from discovery"
	detailDiscoveryUnavailable = "Java discovery unavailable"
)

func (c *Collector) setTarget(t targetState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.targets[t.Instance()] = t
}

// settleTarget shows an attachment outcome, unless a scan has replaced the
// attaching status in the meantime.
func (c *Collector) settleTarget(instance string, a attempt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.targets[instance]
	if !ok {
		return
	}
	t.MayBeLoaded = a.mayBeLoaded()
	if t.Status == statusAttaching {
		t.Status, t.Detail = a.Status, a.Detail
	}
	c.targets[instance] = t
}

func (c *Collector) markDiscoveryUnavailable() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for instance, t := range c.targets {
		t.Status, t.Detail = statusUnverified, detailDiscoveryUnavailable
		c.targets[instance] = t
	}
}

func (c *Collector) dropTargetsExcept(instances map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for instance := range c.targets {
		if !instances[instance] {
			delete(c.targets, instance)
		}
	}
}
