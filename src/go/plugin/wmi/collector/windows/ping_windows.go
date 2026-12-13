// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import "syscall"

// rawSocketPermissionErrnos are the errors with which Windows refuses a raw
// ICMP socket to an account that is not an administrator. The Netdata service
// runs as LocalSystem, which may open one.
var rawSocketPermissionErrnos = []syscall.Errno{syscall.WSAEACCES}
