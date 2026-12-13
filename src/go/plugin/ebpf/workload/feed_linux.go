// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"context"
	"errors"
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

func openScopeFeed(parent context.Context, publish func(classification), warn func(string, ...any)) (func(), error) {
	dir, err := openScopeDirectory()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(parent)
	var wg sync.WaitGroup
	var listeners []*net.UnixListener
	closeFeed := func() {
		cancel()
		for _, l := range listeners {
			_ = l.Close()
		}
		wg.Wait()
		_ = dir.Close()
	}
	for _, role := range []string{"apps", "cgroups"} {
		l, err := listenScope(dir, role)
		if err != nil {
			closeFeed()
			return nil, err
		}
		listeners = append(listeners, l)
		wg.Add(1)
		go func() {
			defer wg.Done()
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
				err = readClassifications(ctx, role, c.Read, func(m classification) error {
					if m.readerTID != 0 {
						m.ready = func() error {
							_, err := c.Write([]byte{'R'})
							return err
						}
						m.retry = func() { _ = c.Close() }
					}
					publish(m)
					return ctx.Err()
				})
				stop()
				_ = c.Close()
				if ctx.Err() != nil {
					return
				}
				if err != nil && !errors.Is(err, io.EOF) {
					warn("%s process classifications: %v", role, err)
				}
				publish(classification{role: role, closed: true})
			}
		}()
	}
	return closeFeed, nil
}
