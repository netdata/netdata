// SPDX-License-Identifier: GPL-3.0-or-later

package peercred

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Layout of linux/sock_diag.h and linux/inet_diag.h.
const (
	sockDiagByFamily = 20

	diagRequestSize = 56
	requestFamily   = 0
	requestProtocol = 1
	requestStates   = 4
	requestSocketID = 8

	diagMessageSize = 72
	messageState    = 1
	messageSocketID = 4
	messageUID      = 64
	messageInode    = 68

	socketIDLocalPort  = 0
	socketIDRemotePort = 2
	socketIDLocal      = 4
	socketIDRemote     = 20
	socketIDCookie     = 40
)

// findByNetlink asks the kernel for one socket. It needs no privileges.
func findByNetlink(local, remote netip.AddrPort) (socket, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return socket{}, err
	}
	defer unix.Close(fd)
	if err := unix.Sendto(fd, diagRequest(local, remote), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return socket{}, err
	}
	// The kernel has queued its reply before Sendto returns.
	reply := make([]byte, 4096)
	n, from, err := unix.Recvfrom(fd, reply, unix.MSG_DONTWAIT)
	if err != nil {
		return socket{}, err
	}
	if sender, ok := from.(*unix.SockaddrNetlink); !ok || sender.Pid != 0 {
		return socket{}, errors.New("netlink reply from another process")
	}
	return parseDiagReply(reply[:n], local, remote)
}

func diagRequest(local, remote netip.AddrPort) []byte {
	req := make([]byte, unix.SizeofNlMsghdr+diagRequestSize)
	binary.NativeEndian.PutUint32(req[0:], uint32(len(req)))
	binary.NativeEndian.PutUint16(req[4:], sockDiagByFamily)
	binary.NativeEndian.PutUint16(req[6:], unix.NLM_F_REQUEST)

	body := req[unix.SizeofNlMsghdr:]
	// This family also finds IPv6 sockets with mapped addresses, as Java uses them.
	body[requestFamily] = unix.AF_INET
	body[requestProtocol] = unix.IPPROTO_TCP
	binary.NativeEndian.PutUint32(body[requestStates:], ^uint32(0))

	id := body[requestSocketID:]
	binary.BigEndian.PutUint16(id[socketIDLocalPort:], local.Port())
	binary.BigEndian.PutUint16(id[socketIDRemotePort:], remote.Port())
	copy(id[socketIDLocal:], local.Addr().Unmap().AsSlice())
	copy(id[socketIDRemote:], remote.Addr().Unmap().AsSlice())
	binary.NativeEndian.PutUint64(id[socketIDCookie:], ^uint64(0)) // any
	return req
}

func parseDiagReply(reply []byte, local, remote netip.AddrPort) (socket, error) {
	if len(reply) < unix.SizeofNlMsghdr+4 {
		return socket{}, errors.New("short netlink reply")
	}
	body := reply[unix.SizeofNlMsghdr:]
	if binary.NativeEndian.Uint16(reply[4:]) == unix.NLMSG_ERROR {
		return socket{}, syscall.Errno(-int32(binary.NativeEndian.Uint32(body)))
	}
	if len(body) < diagMessageSize {
		return socket{}, errors.New("short netlink reply")
	}
	id := body[messageSocketID:]
	if binary.BigEndian.Uint16(id[socketIDLocalPort:]) != local.Port() ||
		binary.BigEndian.Uint16(id[socketIDRemotePort:]) != remote.Port() {
		return socket{}, errors.New("netlink reply for another socket")
	}
	return socket{
		uid:   binary.NativeEndian.Uint32(body[messageUID:]),
		inode: binary.NativeEndian.Uint32(body[messageInode:]),
		state: body[messageState],
	}, nil
}

// findInProcfs serves hosts where a security policy denies netlink.
func findInProcfs(local, remote netip.AddrPort) (socket, error) {
	// The first 96 bits of a mapped IPv6 address, in the byte order of procfs.
	mapped := fmt.Sprintf("0000000000000000%08X", binary.NativeEndian.Uint32([]byte{0, 0, 0xff, 0xff}))
	for path, prefix := range map[string]string{"/proc/net/tcp6": mapped, "/proc/net/tcp": ""} {
		s, err := findInTable(path, prefix+procfsAddress(local), prefix+procfsAddress(remote))
		if err == nil {
			return s, nil
		}
	}
	return socket{}, os.ErrNotExist
}

func procfsAddress(a netip.AddrPort) string {
	return fmt.Sprintf("%08X:%04X", binary.NativeEndian.Uint32(a.Addr().Unmap().AsSlice()), a.Port())
}

func findInTable(path, local, remote string) (socket, error) {
	const (
		localColumn  = 1
		remoteColumn = 2
		stateColumn  = 3
		uidColumn    = 7
		inodeColumn  = 9
	)
	file, err := os.Open(path)
	if err != nil {
		return socket{}, err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	for lines.Scan() {
		f := strings.Fields(lines.Text())
		if len(f) <= inodeColumn || f[localColumn] != local || f[remoteColumn] != remote {
			continue
		}
		state, stateErr := strconv.ParseUint(f[stateColumn], 16, 8)
		uid, uidErr := strconv.ParseUint(f[uidColumn], 10, 32)
		inode, inodeErr := strconv.ParseUint(f[inodeColumn], 10, 32)
		return socket{
			uid:   uint32(uid),
			inode: uint32(inode),
			state: uint8(state),
		}, errors.Join(stateErr, uidErr, inodeErr)
	}
	return socket{}, errors.Join(os.ErrNotExist, lines.Err())
}
