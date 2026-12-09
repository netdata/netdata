// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package pinger

import "syscall"

const errMessageTooLarge = syscall.EMSGSIZE
