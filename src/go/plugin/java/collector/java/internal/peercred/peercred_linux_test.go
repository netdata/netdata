// SPDX-License-Identifier: GPL-3.0-or-later

package peercred

import (
	"net"
	"net/netip"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

var finders = map[string]finder{
	"netlink": findByNetlink,
	"procfs":  findInProcfs,
}

func TestFind(t *testing.T) {
	for method, find := range finders {
		for client, dial := range map[string]func(*testing.T, *net.TCPListener, int) int{
			"IPv4 socket": func(t *testing.T, l *net.TCPListener, port int) int {
				return dialFrom(t, l, "127.0.0.1", port)
			},
			"mapped IPv6 socket": dialMapped,
		} {
			t.Run(method+"/"+client, func(t *testing.T) {
				listener := listen(t)
				// Two addresses can use the same port. Each connection must lead to its own socket.
				otherFD := dialFrom(t, listener, "127.0.0.2", 0)
				other := accept(t, listener)
				fd := dial(t, listener, other.RemoteAddr().(*net.TCPAddr).Port)
				conn := accept(t, listener)

				for conn, fd := range map[*net.TCPConn]int{conn: fd, other: otherFD} {
					got, err := find(addresses(conn))
					require.NoError(t, err)
					assert.Equal(t, socket{uid: uint32(os.Geteuid()), inode: inodeOf(t, fd), state: tcpEstablished}, got)
				}
			})
		}
		t.Run(method+"/no such connection", func(t *testing.T) {
			listener := listen(t)
			server := listener.Addr().(*net.TCPAddr).AddrPort()
			_, err := find(netip.AddrPortFrom(server.Addr(), 1), server)
			require.Error(t, err)
		})
	}
}

func TestOwner(t *testing.T) {
	account := uint32(1001)
	// Tests can run as root, whose connections are refused.
	as := func(find finder) finder {
		return func(local, remote netip.AddrPort) (socket, error) {
			s, err := find(local, remote)
			if s.inode != 0 {
				s.uid = account
			}
			return s, err
		}
	}
	reset := func(t *testing.T, fd int) {
		require.NoError(t, unix.SetsockoptLinger(fd, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1}))
		require.NoError(t, unix.Close(fd))
	}
	tests := map[string]struct {
		// change runs between the client's connection and the lookup.
		change func(t *testing.T, l *net.TCPListener, fd, port int)
		ok     bool
	}{
		"connected":   {change: func(*testing.T, *net.TCPListener, int, int) {}, ok: true},
		"closed":      {change: func(t *testing.T, _ *net.TCPListener, fd, _ int) { require.NoError(t, unix.Close(fd)) }},
		"half closed": {change: func(t *testing.T, _ *net.TCPListener, fd, _ int) { require.NoError(t, unix.Shutdown(fd, unix.SHUT_WR)) }},
		"reset":       {change: func(t *testing.T, _ *net.TCPListener, fd, _ int) { reset(t, fd) }},
		"port reused": {change: func(t *testing.T, l *net.TCPListener, fd, port int) {
			reset(t, fd)
			dialFrom(t, l, "127.0.0.1", port)
		}},
	}
	for method, find := range finders {
		for name, test := range tests {
			t.Run(method+"/"+name, func(t *testing.T) {
				listener := listen(t)
				fd := dialFrom(t, listener, "127.0.0.1", 0)
				conn := accept(t, listener)
				test.change(t, listener, fd, conn.RemoteAddr().(*net.TCPAddr).Port)

				uid, err := owner(conn, as(find))
				if !test.ok {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, account, uid)
			})
		}
	}
}

func TestOwnerRefusesSocket(t *testing.T) {
	listener := listen(t)
	dialFrom(t, listener, "127.0.0.1", 0)
	conn := accept(t, listener)
	for name, s := range map[string]socket{
		"root":           {uid: 0, inode: 1, state: tcpEstablished},
		"no process":     {uid: 1001, inode: 0, state: tcpEstablished},
		"closing":        {uid: 1001, inode: 1, state: tcpEstablished + 1},
		"no such socket": {},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := owner(conn, func(netip.AddrPort, netip.AddrPort) (socket, error) { return s, nil })
			require.EqualError(t, err, "the client has no unprivileged owner")
		})
	}
}

func TestNew(t *testing.T) {
	lookup, err := New()
	require.NoError(t, err)
	listener := listen(t)
	dialFrom(t, listener, "127.0.0.1", 0)
	uid, err := lookup(accept(t, listener))
	if os.Geteuid() == 0 {
		require.Error(t, err)
		return
	}
	require.NoError(t, err)
	assert.Equal(t, uint32(os.Geteuid()), uid)
}

func TestWorks(t *testing.T) {
	own := uint32(os.Geteuid())
	for name, test := range map[string]struct {
		found socket
		err   error
		want  bool
	}{
		"own socket":      {found: socket{uid: own, inode: 1, state: tcpEstablished}, want: true},
		"denied":          {err: os.ErrPermission},
		"wrong account":   {found: socket{uid: own + 1, inode: 1, state: tcpEstablished}},
		"no inode":        {found: socket{uid: own, state: tcpEstablished}},
		"not established": {found: socket{uid: own, inode: 1}},
	} {
		t.Run(name, func(t *testing.T) {
			got := works(func(netip.AddrPort, netip.AddrPort) (socket, error) { return test.found, test.err })
			assert.Equal(t, test.want, got)
		})
	}
	for method, find := range finders {
		t.Run(method, func(t *testing.T) { assert.True(t, works(find)) })
	}
}

func listen(t *testing.T) *net.TCPListener {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func accept(t *testing.T, l *net.TCPListener) *net.TCPConn {
	t.Helper()
	conn, err := l.AcceptTCP()
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func addresses(accepted *net.TCPConn) (client, server netip.AddrPort) {
	return accepted.RemoteAddr().(*net.TCPAddr).AddrPort(), accepted.LocalAddr().(*net.TCPAddr).AddrPort()
}

// dialFrom returns the descriptor of a client with this address. Port 0 selects any.
func dialFrom(t *testing.T, l *net.TCPListener, host string, port int) int {
	t.Helper()
	fd := newSocket(t, unix.AF_INET)
	require.NoError(t, unix.Bind(fd, &unix.SockaddrInet4{Port: port, Addr: netip.MustParseAddr(host).As4()}))
	server := l.Addr().(*net.TCPAddr).AddrPort()
	require.NoError(t, unix.Connect(fd, &unix.SockaddrInet4{Port: int(server.Port()), Addr: server.Addr().As4()}))
	return fd
}

func dialMapped(t *testing.T, l *net.TCPListener, port int) int {
	t.Helper()
	fd := newSocket(t, unix.AF_INET6)
	loopback := netip.MustParseAddr("::ffff:127.0.0.1").As16()
	require.NoError(t, unix.Bind(fd, &unix.SockaddrInet6{Port: port, Addr: loopback}))
	require.NoError(t, unix.Connect(fd, &unix.SockaddrInet6{Port: l.Addr().(*net.TCPAddr).Port, Addr: loopback}))
	return fd
}

func newSocket(t *testing.T, family int) int {
	t.Helper()
	fd, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1))
	// A test can have closed it already. Closing a reused number would break another one.
	inode := inodeOf(t, fd)
	t.Cleanup(func() {
		if link, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd)); err == nil &&
			link == "socket:["+strconv.FormatUint(uint64(inode), 10)+"]" {
			_ = unix.Close(fd)
		}
	})
	return fd
}

func inodeOf(t *testing.T, fd int) uint32 {
	t.Helper()
	var st unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &st))
	return uint32(st.Ino)
}
