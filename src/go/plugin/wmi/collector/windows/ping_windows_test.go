// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import "syscall"

// rawSocketRefusals are the errors with which Windows refuses a raw ICMP socket
// to an account that is not an administrator.
var rawSocketRefusals = map[string]syscall.Errno{
	"denied to a non-administrator": syscall.WSAEACCES,
}
