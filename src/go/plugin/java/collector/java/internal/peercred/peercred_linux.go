// SPDX-License-Identifier: GPL-3.0-or-later

package peercred

import (
	"errors"
	"net"
	"net/netip"
	"os"

	"golang.org/x/sys/unix"
)

// tcpEstablished is TCP_ESTABLISHED in the kernel's enumeration of socket states.
const tcpEstablished = 1

// socket is one end of a connection as the kernel describes it.
type socket struct {
	uid   uint32
	inode uint32
	state uint8
}

// finder returns the socket with these local and remote addresses.
type finder func(local, remote netip.AddrPort) (socket, error)

// New selects a method that works on this host. The second one reads every TCP
// socket. It must never serve as a fallback for a single failed lookup, because
// any client could then slow down the receiver.
func New() (Lookup, error) {
	for _, find := range []finder{findByNetlink, findInProcfs} {
		if works(find) {
			return func(conn *net.TCPConn) (uint32, error) { return owner(conn, find) }, nil
		}
	}
	return nil, errors.New("cannot determine which account owns a local connection")
}

func owner(conn *net.TCPConn, find finder) (uint32, error) {
	client, server := conn.RemoteAddr().(*net.TCPAddr).AddrPort(), conn.LocalAddr().(*net.TCPAddr).AddrPort()
	s, err := find(client, server)
	if err != nil {
		return 0, err
	}
	// A socket without a process has no inode and, on most kernels, belongs to root.
	if s.uid == 0 || s.inode == 0 || s.state != tcpEstablished {
		return 0, errors.New("the client has no unprivileged owner")
	}
	// Check last. The client's port is free for others once this end has seen the
	// connection close, so the socket above may belong to a later connection.
	if !isEstablished(conn) {
		return 0, errors.New("the client has closed the connection")
	}
	return s.uid, nil
}

func isEstablished(conn *net.TCPConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	established := false
	err = raw.Control(func(fd uintptr) {
		info, err := unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
		established = err == nil && info.State == tcpEstablished
	})
	return err == nil && established
}

// works looks up a connection of this process.
func works(find finder) bool {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return false
	}
	defer listener.Close()
	client, err := net.DialTCP("tcp4", nil, listener.Addr().(*net.TCPAddr))
	if err != nil {
		return false
	}
	defer client.Close()
	s, err := find(client.LocalAddr().(*net.TCPAddr).AddrPort(), client.RemoteAddr().(*net.TCPAddr).AddrPort())
	return err == nil && s.uid == uint32(os.Geteuid()) && s.inode != 0 && s.state == tcpEstablished
}
