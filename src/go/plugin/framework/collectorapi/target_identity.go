// SPDX-License-Identifier: GPL-3.0-or-later

package collectorapi

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentifier is an optional CollectorV1 or CollectorV2 capability for
// jobs that several Agents share for high availability. It states, from
// configuration alone, what the job monitors, so that every Agent with the
// same configuration derives the same ownership unit
// (plugin/framework/ownershipunit/README.md).
//
// The job manager calls it on a separate collector instance that has the
// job's configuration applied as written: secret references are not
// resolved, and Init has not run. It is called only for a shared job whose
// unit is not already fixed by a manual name or a configured vnode.
//
// Implementations MUST NOT do I/O, read files or resolve anything, and MUST
// NOT include credentials in the input. Return the zero value when the
// configuration does not identify the target; the job name is used then.
// Once shipped, the input is a compatibility contract: changing it changes
// the identifier, and Agents on different versions stop agreeing.
type TargetIdentifier interface {
	TargetIdentity() (ownershipunit.TargetIdentity, error)
}
