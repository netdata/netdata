// SPDX-License-Identifier: GPL-3.0-or-later

package peercred

import (
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// tcpEstablished is TCP_ESTABLISHED in the kernel's enumeration of socket states.
const tcpEstablished = 1

// probeTimeout ends the probe on a host that drops local connections without an
// answer. The kernel would try for more than a minute.
const probeTimeout = 2 * time.Second

// socket is one end of a connection as the kernel describes it.
type socket struct {
	uid   uint32
	inode uint32
	state uint8
}

// New fails with the cause when this host does not answer lookups.
func New() (Lookup, error) {
	if err := probe(); err != nil {
		return nil, fmt.Errorf("cannot determine which account owns a local connection: %w", explain(err))
	}
	return owner, nil
}

func owner(conn *net.TCPConn) (uint32, error) {
	s, err := find(conn.RemoteAddr().(*net.TCPAddr).AddrPort(), conn.LocalAddr().(*net.TCPAddr).AddrPort())
	if err != nil {
		return 0, err
	}
	if !s.hasUnprivilegedOwner() {
		return 0, errors.New("the client has no unprivileged owner")
	}
	// Check last. The client's port is free for others once this end has seen the
	// connection close, so the socket above may belong to a later connection.
	if !isEstablished(conn) {
		return 0, errors.New("the client has closed the connection")
	}
	return s.uid, nil
}

// hasUnprivilegedOwner is false for a socket without a process, too. It has no
// inode and, on most kernels, belongs to root.
func (s socket) hasUnprivilegedOwner() bool {
	return s.uid != 0 && s.inode != 0 && s.state == tcpEstablished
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

// probe looks up a connection of this process.
func probe() error {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return err
	}
	defer listener.Close()
	client, err := net.DialTimeout("tcp4", listener.Addr().String(), probeTimeout)
	if err != nil {
		return err
	}
	defer client.Close()
	s, err := find(client.LocalAddr().(*net.TCPAddr).AddrPort(), client.RemoteAddr().(*net.TCPAddr).AddrPort())
	if err != nil {
		return err
	}
	if s.uid != uint32(os.Geteuid()) || s.inode == 0 || s.state != tcpEstablished {
		return errors.New("the kernel describes another socket")
	}
	return nil
}

// explain names the cause of a failed probe. Its socket exists, so the kernel
// reports a missing entry only when nothing serves requests about TCP.
func explain(err error) error {
	switch {
	case errors.Is(err, unix.ENOENT), errors.Is(err, unix.EPROTONOSUPPORT):
		return fmt.Errorf("the kernel module tcp_diag is not available: %w", err)
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM), errors.Is(err, unix.EAFNOSUPPORT):
		return fmt.Errorf("a security policy denies netlink sockets: %w", err)
	}
	return err
}
