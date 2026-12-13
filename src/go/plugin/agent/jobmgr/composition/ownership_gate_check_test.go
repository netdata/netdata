// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/require"
)

// gateClock is the controlled clock of the gate's claim deadlines.
type gateClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *gateClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *gateClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// checkingGate forwards to the run's gate and checks after every reconcile
// that the job's registration equals its record's claim: the one writer of
// each side agrees.
type checkingGate struct {
	joboutput.OwnershipGate
	t          testing.TB
	records    atomic.Pointer[joboutput.DynCfgJobController]
	active     atomic.Bool
	reconciles atomic.Int64
	reads      atomic.Int64 // Claim calls of the job manager
	// onDecide, when set, runs once inside the next deciding read.
	onDecide atomic.Pointer[func()]
}

func (c *checkingGate) Decide(id string, unit ownershipunit.Unit) bool {
	if hook := c.onDecide.Swap(nil); hook != nil {
		(*hook)()
	}
	return c.OwnershipGate.Decide(id, unit)
}

func (c *checkingGate) Claim(id string) (ownershipunit.Unit, string, bool, bool) {
	c.reads.Add(1)
	return c.OwnershipGate.Claim(id)
}

func (c *checkingGate) Reconcile(id string, unit ownershipunit.Unit, claimant string, dormant bool) {
	c.reconciles.Add(1)
	c.OwnershipGate.Reconcile(id, unit, claimant, dormant)
	c.checkAfter(id)
}

func (c *checkingGate) Release(id string) {
	c.reconciles.Add(1)
	c.OwnershipGate.Release(id)
	c.checkAfter(id)
}

func (c *checkingGate) checkAfter(id string) {
	if !c.active.Load() {
		return
	}
	if mismatch := c.mismatch(id); mismatch != "" {
		c.t.Errorf("after reconciling %q: %s", id, mismatch)
	}
}

// mismatch describes how the job's registration differs from its record's
// claim, or returns "". A dormant claim the gate released at its deadline
// agrees with no registration.
func (c *checkingGate) mismatch(id string) string {
	records := c.records.Load()
	if records == nil {
		return ""
	}
	claim, enabled := records.OwnershipClaim(id)
	if !claim.HoldsUnit() {
		claim = nil // a node-only claim never reaches the gate
	}
	unit, claimant, dormant, ok := c.OwnershipGate.Claim(id)
	switch {
	case claim == nil && ok:
		return "the gate holds a unit the record does not claim"
	case claim == nil:
		return ""
	case !ok && !claim.Dormant:
		return "the record holds a unit the gate does not"
	case !ok:
		return ""
	case unit != claim.Unit || claimant != claim.Claimant:
		return "the gate holds another claim than the record"
	case dormant != claim.Dormant:
		return "the gate and the record disagree on dormancy"
	case !claim.Dormant && !enabled:
		return "a held claim belongs to a record that is not enabled"
	}
	return ""
}

// nodeMismatch describes how the node index differs from the job's claim,
// or "" when it holds a node exactly while the claim does and holds the job
// as waiting exactly while its claim is a node refusal.
func (c *checkingGate) nodeMismatch(id string) string {
	records := c.records.Load()
	if records == nil {
		return ""
	}
	claim, _ := records.OwnershipClaim(id)
	switch held := records.NodeHeld(id); {
	case claim.HoldsNode() && !held:
		return "the record's claim holds a node the index does not"
	case !claim.HoldsNode() && held:
		return "the index holds a node the record's claim does not"
	}
	if waiting, refused := records.NodeWaiting(id); waiting != refused {
		return "the index's waiting set and the record's node refusal disagree"
	}
	return ""
}

// claimsAgree waits until the job's registration equals its record's claim,
// and the node index holds a node exactly while the claim does.
func (h *gateHarness) claimsAgree() {
	h.t.Helper()
	if h.check == nil {
		return
	}
	var last string
	require.Eventually(h.t, func() bool {
		last = h.check.mismatch(gateJobID)
		if last == "" {
			last = h.check.nodeMismatch(gateJobID)
		}
		return last == ""
	}, 5*time.Second, time.Millisecond, "registration and record disagree")
	if last != "" {
		h.t.Log(last)
	}
	h.nodeIndexAgrees()
}

// advance moves the gate's clock and wakes its worker to apply deadlines.
func (h *gateHarness) advance(d time.Duration) {
	h.clockGate.advance(d)
	h.gate.OnChange(gateJobID)
}
