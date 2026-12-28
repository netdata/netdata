// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"golang.org/x/sys/unix"
)

func privateSocket() (net.Conn, *os.File, error) {
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	parent := os.NewFile(uintptr(pair[0]), "dns-parent")
	child := os.NewFile(uintptr(pair[1]), "dns-child")
	defer parent.Close()
	conn, err := net.FileConn(parent)
	if err != nil {
		_ = child.Close()
		return nil, nil, err
	}
	return conn, child, nil
}

func launchHistory(ctx context.Context) (*companion, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	record, stdin, err := privateSocket()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	query, stdout, err := privateSocket()
	if err != nil {
		_ = record.Close()
		return nil, err
	}
	defer stdout.Close()
	binary := filepath.Join(filepath.Dir(exe), "nd-eventjournal")
	p, err := ndexec.StartUnprivilegedProcess(ctx, ndexec.ProcessOptions{Stdin: stdin, Stdout: stdout}, binary, "ebpf-dns")
	if err != nil {
		_ = record.Close()
		_ = query.Close()
		return nil, err
	}
	return &companion{record: record, query: query, wait: p.Wait}, nil
}

func serviceIdentity(b bootstrap) bool {
	real, uid, saved := unix.Getresuid()
	group, gid, savedGroup := unix.Getresgid()
	if uid == 0 || real != uid || saved != uid || gid == 0 || group != gid || savedGroup != gid {
		return false
	}
	if b.UID != 0 && (b.UID != uid || b.GID != gid) {
		return false
	}
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var caps [2]unix.CapUserData
	if unix.Capget(&header, &caps[0]) != nil {
		return false
	}
	// Ambient capabilities are a subset of both permitted and inheritable.
	return caps == [2]unix.CapUserData{}
}

// ServeCompanion runs only in the capability-free helper. Neither socket
// accepts connections from outside the inherited descriptor pair.
func ServeCompanion(serve QueryServer) error {
	rec, err := net.FileConn(os.Stdin)
	if err != nil {
		return err
	}
	defer rec.Close()
	q, err := net.FileConn(os.Stdout)
	if err != nil {
		return err
	}
	defer q.Close()
	_ = os.Stdin.Close()
	_ = os.Stdout.Close()
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-done:
			return
		case <-term:
		}
		// A service-wide signal may precede the parent's final barrier.
		select {
		case <-done:
		case <-time.After(drainBudget):
			_ = rec.Close()
			_ = q.Close()
		}
	}()
	return serveOwner(rec, q, serve, serviceIdentity)
}
