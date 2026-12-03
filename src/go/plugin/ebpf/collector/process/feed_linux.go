// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

// The kernel supplies credentials for both ends. The publisher separately
// verifies the listener before sending application names or cgroup labels.
func trustedPublisher(c *net.UnixConn) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var trusted bool
	err = raw.Control(func(fd uintptr) {
		peer, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		trusted = err == nil && (peer.Uid == 0 || peer.Uid == uint32(os.Getuid()))
	})
	return err == nil && trusted
}

func openScopeFeed(parent context.Context, warn func(string, ...any)) (*scopeFeed, error) {
	ctx, cancel := context.WithCancel(parent)
	messages := make(chan classification)
	var wg sync.WaitGroup
	var listeners []*net.UnixListener
	closeFeed := func() {
		cancel()
		for _, l := range listeners {
			_ = l.Close()
		}
		wg.Wait()
	}
	for _, role := range []string{"apps", "cgroups"} {
		addr := &net.UnixAddr{Name: fmt.Sprintf("@netdata.ebpf.process.v1.%d.%s", os.Getuid(), role), Net: "unixpacket"}
		l, err := net.ListenUnix(addr.Net, addr)
		if err != nil {
			closeFeed()
			return nil, err
		}
		listeners = append(listeners, l)
		wg.Add(1)
		go func() {
			defer wg.Done()
			send := func(m classification) bool {
				select {
				case messages <- m:
					return true
				case <-ctx.Done():
					return false
				}
			}
			for ctx.Err() == nil {
				c, err := l.AcceptUnix()
				if err != nil {
					return
				}
				if !trustedPublisher(c) {
					_ = c.Close()
					continue
				}
				stop := context.AfterFunc(ctx, func() { _ = c.Close() })
				err = readClassifications(ctx, role, c.Read, func(m classification) bool {
					if m.readerTID == 0 {
						return send(m)
					}
					m.armed = make(chan bool, 1)
					if !send(m) {
						return false
					}
					select {
					case <-ctx.Done():
						return false
					case ready := <-m.armed:
						if ready {
							_, err := c.Write([]byte{'R'})
							return err == nil
						}
						// No scoped reads are requested when this kernel cannot
						// witness the classifier. Keep ordinary apps scans active.
						return true
					}
				})
				stop()
				_ = c.Close()
				if ctx.Err() != nil {
					return
				}
				if err != nil && !errors.Is(err, io.EOF) {
					warn("%s process classifications: %v", role, err)
				}
				if !send(classification{role: role, closed: true}) {
					return
				}
			}
		}()
	}
	return &scopeFeed{messages, closeFeed}, nil
}
