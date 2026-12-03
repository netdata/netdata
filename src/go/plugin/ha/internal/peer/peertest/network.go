// SPDX-License-Identifier: GPL-3.0-or-later

// Package peertest runs peer membership over loopback in tests, on a network that can cut traffic between members.
package peertest

import (
	"errors"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
)

// Network drops traffic between cut address pairs. Every member's transport drops its own outbound traffic to a cut
// address, so a cut stops traffic both ways.
type Network struct {
	mu      sync.Mutex
	blocked map[[2]string]bool
	// holdDials makes a dial to a cut address wait for its timeout, as a dial whose packets are dropped does.
	holdDials bool
}

func NewNetwork() *Network {
	return &Network{
		blocked: make(map[[2]string]bool),
	}
}

// Isolate cuts addr from every other address in others.
func (n *Network) Isolate(addr string, others []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, o := range others {
		if o != addr {
			n.blocked[[2]string{addr, o}] = true
			n.blocked[[2]string{o, addr}] = true
		}
	}
}

// HoldBlockedDials makes every later dial to a cut address wait for its timeout before it fails, as a dial whose
// packets are dropped does. By default such a dial fails at once.
func (n *Network) HoldBlockedDials() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.holdDials = true
}

// Heal restores all traffic.
func (n *Network) Heal() {
	n.mu.Lock()
	defer n.mu.Unlock()
	clear(n.blocked)
}

func (n *Network) isBlocked(from, to string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.blocked[[2]string{from, to}]
}

func (n *Network) holdsDials() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.holdDials
}

// Transport returns a factory of loopback transports bound to listen, on this network.
func (n *Network) Transport(listen string) func() (memberlist.NodeAwareTransport, error) {
	return func() (memberlist.NodeAwareTransport, error) {
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			return nil, err
		}
		p, err := strconv.Atoi(port)
		if err != nil {
			return nil, err
		}
		t, err := memberlist.NewNetTransport(&memberlist.NetTransportConfig{
			BindAddrs: []string{host},
			BindPort:  p,
		})
		if err != nil {
			return nil, err
		}
		return &transport{
			NetTransport: t,
			self:         listen,
			net:          n,
		}, nil
	}
}

type transport struct {
	*memberlist.NetTransport
	self string
	net  *Network
}

var errBlocked = errors.New("blocked by the test network")

func (t *transport) WriteTo(b []byte, addr string) (time.Time, error) {
	if t.net.isBlocked(t.self, addr) {
		return time.Now(), nil
	}
	return t.NetTransport.WriteTo(b, addr)
}

func (t *transport) WriteToAddress(b []byte, a memberlist.Address) (time.Time, error) {
	return t.WriteTo(b, a.Addr)
}

func (t *transport) DialTimeout(addr string, timeout time.Duration) (net.Conn, error) {
	if t.net.isBlocked(t.self, addr) {
		if t.net.holdsDials() {
			time.Sleep(timeout)
		}
		return nil, errBlocked
	}
	return t.NetTransport.DialTimeout(addr, timeout)
}

func (t *transport) DialAddressTimeout(a memberlist.Address, timeout time.Duration) (net.Conn, error) {
	return t.DialTimeout(a.Addr, timeout)
}

// FreeAddr returns a loopback address whose port is free for both TCP and UDP at the time of the call.
func FreeAddr(t testing.TB) string {
	t.Helper()
	for range 20 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		u, err := net.ListenPacket("udp", addr)
		_ = l.Close()
		if err != nil {
			continue
		}
		_ = u.Close()
		return addr
	}
	t.Fatal("no free loopback port")
	return ""
}
