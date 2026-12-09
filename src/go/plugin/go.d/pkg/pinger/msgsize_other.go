// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package pinger

import "syscall"

// errMessageTooLarge is the error of a write the local kernel rejects as too large.
const errMessageTooLarge = syscall.EMSGSIZE
