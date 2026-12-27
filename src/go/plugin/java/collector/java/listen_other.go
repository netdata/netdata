// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux

package java

import (
	"net"
)

func listenReserved(network, address string) (net.Listener, error) {
	return net.Listen(network, address)
}
