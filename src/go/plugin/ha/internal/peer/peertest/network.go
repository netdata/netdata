// SPDX-License-Identifier: GPL-3.0-or-later

// Package peertest runs peer membership over loopback in tests, on a network that can cut traffic between members.
package peertest

import (
	"errors"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
)

// Network drops traffic between cut address pairs. Every member's transport drops its own outbound traffic to a cut
// address, so a cut stops traffic both ways.
type Network struct {
	mu      sync.Mutex
	blocked map[[2]string]bool
	forward map[string]string
	dials   map[string]int
	// holdDials makes a dial to a cut address wait for its timeout, as a dial whose packets are dropped does.
	holdDials bool
}

func NewNetwork() *Network {
	return &Network{
		blocked: make(map[[2]string]bool),
		forward: make(map[string]string),
		dials:   make(map[string]int),
	}
}

// ForwardTCP models a second address reaching a member's TCP listener. UDP is unaffected.
func (n *Network) ForwardTCP(addr, target string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.forward[addr] = target
}

// Dials counts TCP attempts to addr, including unsuccessful ones, before forwarding.
func (n *Network) Dials(addr string) int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.dials[addr]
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
	t.net.mu.Lock()
	t.net.dials[addr]++
	if target, ok := t.net.forward[addr]; ok {
		addr = target
	}
	t.net.mu.Unlock()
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

const firstTestPort = 32768

// TCP ephemeral ports can fall in a range unavailable to UDP on Windows. Probe
// explicit ports in random order so separate test processes start at different
// candidates. Within a process, don't reuse a candidate until the pool wraps:
// tests allocate addresses for several peers before starting any listeners.
var (
	portOrder = rand.Perm(65536 - firstTestPort)
	nextPort  atomic.Uint32
)

// FreeAddr returns a loopback address whose port is free for both TCP and UDP at the time of the call.
func FreeAddr(t testing.TB) string {
	t.Helper()
	var lastErr error
	for range portOrder {
		i := (nextPort.Add(1) - 1) % uint32(len(portOrder))
		addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(firstTestPort+portOrder[i]))
		if lastErr = probeAddr(addr); lastErr == nil {
			return addr
		}
	}
	t.Fatalf("no loopback port available for TCP and UDP after %d attempts: %v", len(portOrder), lastErr)
	return ""
}

func probeAddr(addr string) error {
	tcp, err := net.Listen("tcp4", addr)
	if err != nil {
		return err
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", addr)
	if err != nil {
		return err
	}
	return udp.Close()
}
