// SPDX-License-Identifier: GPL-3.0-or-later

package process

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

func openScopeFeed(parent context.Context, warn func(string, ...any)) (*scopeFeed, error) {
	dir, err := openScopeDirectory()
	if err != nil {
		return nil, err
	}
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
			send := func(m classification) error {
				select {
				case messages <- m:
					return nil
				case <-ctx.Done():
					return ctx.Err()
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
				err = readClassifications(ctx, role, c.Read, func(m classification) error {
					if m.readerTID == 0 {
						return send(m)
					}
					m.armed = make(chan error, 1)
					if err := send(m); err != nil {
						return err
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case err := <-m.armed:
						// No scoped reads are requested when this kernel cannot
						// witness the classifier. Keep ordinary apps scans active.
						if errors.Is(err, errors.ErrUnsupported) {
							return nil
						}
						if err != nil {
							return err
						}
						_, err = c.Write([]byte{'R'})
						return err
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
				if err := send(classification{role: role, closed: true}); err != nil {
					return
				}
			}
		}()
	}
	return &scopeFeed{messages, closeFeed}, nil
}
