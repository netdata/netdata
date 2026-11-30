// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package windows

import "syscall"

// rawSocketRefusals are the errors with which the system refuses a raw ICMP
// socket to a process without CAP_NET_RAW or root. Every platform has a
// "denied" entry.
var rawSocketRefusals = map[string]syscall.Errno{
	"refused": syscall.EPERM,
	"denied":  syscall.EACCES,
}
