// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidring reads the process activity records emitted by the released BPF ring probes.
package pidring

type Action uint8

// Event identifies one action by a process at a kernel monotonic time in nanoseconds.
type Event struct {
	TGID   uint32
	Time   uint64
	Action Action
	Error  bool
}
