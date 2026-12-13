// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"sync/atomic"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// countingOwnershipGate refuses every job and counts the calls it gets.
type countingOwnershipGate struct{ calls *atomic.Int64 }

func (g countingOwnershipGate) Collects(string, ownershipunit.Unit) bool {
	g.calls.Add(1)
	return false
}
func (g countingOwnershipGate) Decide(string, ownershipunit.Unit) bool {
	g.calls.Add(1)
	return false
}
func (g countingOwnershipGate) Wait(string, ownershipunit.Unit) bool { g.calls.Add(1); return false }
func (g countingOwnershipGate) Granted(string) (bool, bool)          { g.calls.Add(1); return false, true }
func (g countingOwnershipGate) Installed(string)                     { g.calls.Add(1) }
func (g countingOwnershipGate) Stopped(string)                       { g.calls.Add(1) }
func (g countingOwnershipGate) Claim(string) (ownershipunit.Unit, string, bool, bool) {
	g.calls.Add(1)
	return ownershipunit.Unit{}, "", false, false
}
func (g countingOwnershipGate) Reconcile(string, ownershipunit.Unit, string, bool) { g.calls.Add(1) }
func (g countingOwnershipGate) Release(string)                                     { g.calls.Add(1) }
func (g countingOwnershipGate) Recheck(...string)                                  { g.calls.Add(1) }

// benchOwnershipGate configures a counting gate and returns its call count.
func benchOwnershipGate(config *FactoryConfig) func() int64 {
	calls := &atomic.Int64{}
	config.Ownership = countingOwnershipGate{
		calls: calls,
	}
	return calls.Load
}
