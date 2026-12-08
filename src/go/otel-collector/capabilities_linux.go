// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	if err := enableBindService(); err != nil {
		fmt.Fprintf(os.Stderr, "netdata-otelcol: could not enable CAP_NET_BIND_SERVICE: %v\n", err)
	}
}

func enableBindService() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	if err := unix.Capget(&header, &caps[0]); err != nil {
		return err
	}
	const bind = 1 << unix.CAP_NET_BIND_SERVICE
	if caps[0].Permitted&bind == 0 || caps[0].Effective&bind != 0 {
		return nil
	}

	// The file grants only the permitted bit so exec still works when the
	// container drops this capability. Any Go runtime thread can bind a socket.
	caps[0].Effective |= bind
	_, _, errno := syscall.AllThreadsSyscall(unix.SYS_CAPSET,
		uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(&caps[0])), 0)
	if errno != 0 {
		return errno
	}
	return nil
}
