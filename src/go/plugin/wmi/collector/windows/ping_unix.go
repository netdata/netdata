// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package windows

import "syscall"

// rawSocketPermissionErrnos are the errors with which the system refuses a raw
// ICMP socket to a process without the privilege: CAP_NET_RAW on Linux, root
// elsewhere.
var rawSocketPermissionErrnos = []syscall.Errno{syscall.EPERM, syscall.EACCES}

const pingDisabledMessage = "ICMP ping disabled: the plugin may not open raw ICMP sockets, " +
	"which on Linux requires the CAP_NET_RAW capability"
