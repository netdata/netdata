// SPDX-License-Identifier: GPL-3.0-or-later

package collectorapi

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentifier is an optional CollectorV1 or CollectorV2 capability for
// jobs that several Agents share for high availability. It states, from
// configuration alone, what the job monitors, so that every Agent with the
// same configuration derives the same ownership unit
// (plugin/framework/ownershipunit/README.md).
//
// The job manager calls it on a fresh instance from the module's creator: no
// configuration is applied and Init has not run, so the receiver holds only
// the collector's defaults. The collector passes decode a pointer to a struct
// that names only its identifying fields, and the fields a configuration
// rejection reads, pre-filled with those defaults;
// decode fills it from the job's configuration as written
// (ownershipunit.ConfigDecoder).
// Secret references are not resolved: a reference is hashed as written. A
// typed identifying value, such as a port, SHOULD decode into a string so that
// a reference is accepted too. It is called for every shared job that does not
// report into a configured vnode. When the job's ha option sets a name, the
// result only names the node, and an error is ignored unless it is a
// configuration rejection.
//
// Return ownershipunit.RejectConfig for a configuration that is valid unshared
// but MUST NOT be shared: it fails the job whatever its unit.
//
// Implementations MUST NOT do I/O, read files or resolve anything, and MUST
// NOT include credentials in the input. Return the zero value when the
// configuration does not identify the target; the job name is used then.
// Return decode's error as is. Once shipped, the input is a compatibility
// contract: changing it changes the identifier, and Agents on different
// versions stop agreeing.
type TargetIdentifier interface {
	TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error)
}
