// SPDX-License-Identifier: GPL-3.0-or-later

package pinger

import "golang.org/x/sys/windows"

// errMessageTooLarge is the error of a write the local kernel rejects as too large.
const errMessageTooLarge = windows.WSAEMSGSIZE
