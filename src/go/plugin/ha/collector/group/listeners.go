// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"fmt"
	"net"
	"sync"
)

// Listeners records which group holds which listener port in this process. Two groups never share a port, on any
// address: each group has its own listener, key and members. The process owns one Listeners for every group job.
type Listeners struct {
	mu     sync.Mutex
	byPort map[string]string // port -> group
}

func NewListeners() *Listeners {
	return &Listeners{
		byPort: make(map[string]string),
	}
}

// Holder returns the group other than group that holds the port of listen, or empty.
func (l *Listeners) Holder(listen, group string) string {
	port, err := listenPort(listen)
	if err != nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if holder := l.byPort[port]; holder != group {
		return holder
	}
	return ""
}

// Claim records that group holds the port of listen. It fails when another group holds it.
func (l *Listeners) Claim(listen, group string) error {
	port, err := listenPort(listen)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if holder, ok := l.byPort[port]; ok && holder != group {
		return fmt.Errorf("listen port is used by group %q", holder)
	}
	l.byPort[port] = group
	return nil
}

// Release removes the claim of group on the port of listen.
func (l *Listeners) Release(listen, group string) {
	port, err := listenPort(listen)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byPort[port] == group {
		delete(l.byPort, port)
	}
}

func listenPort(listen string) (string, error) {
	_, port, err := net.SplitHostPort(listen)
	return port, err
}
