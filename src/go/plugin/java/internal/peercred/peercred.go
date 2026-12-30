// SPDX-License-Identifier: GPL-3.0-or-later

// Package peercred tells which local account owns the other end of a loopback
// TCP connection, so that a receiver needs no credentials from its clients.
package peercred

import (
	"net"
)

// Lookup returns the unprivileged account that holds the client end of an
// accepted connection. It fails for root and for a client that no longer holds
// the connection open.
type Lookup func(*net.TCPConn) (uid uint32, err error)
