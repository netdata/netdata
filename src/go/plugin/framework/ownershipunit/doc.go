// SPDX-License-Identifier: GPL-3.0-or-later

// Package ownershipunit resolves the ownership unit of a job that several
// Agents share for high availability: the identifier that is equal on every
// Agent with the same configuration and is known before the job starts.
//
// It owns the "ha" option grammar, the resolution order, the target hash and
// the identifier format. README.md describes the contract.
package ownershipunit
