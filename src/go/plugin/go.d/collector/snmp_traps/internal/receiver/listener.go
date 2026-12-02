// SPDX-License-Identifier: GPL-3.0-or-later

package receiver

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	maxDatagramSize          = 8192
	listenerReadErrorBackoff = 100 * time.Millisecond
)

type listenerEndpoint struct {
	conn *net.UDPConn
	cfg  Endpoint
}

type listener struct {
	endpoints []listenerEndpoint
	report    Reporter
	mu        sync.Mutex
	closed    bool
	wg        sync.WaitGroup
}

func newListener(plan ListenPlan, report Reporter) (*listener, []Event, error) {
	return newListenerWithReadBuffer(plan, report, func(conn *net.UDPConn, bytes int) error {
		return conn.SetReadBuffer(bytes)
	})
}

func newListenerWithReadBuffer(plan ListenPlan, report Reporter, setReadBuffer func(*net.UDPConn, int) error) (*listener, []Event, error) {
	l := &listener{report: report}
	var bindEvents []Event

	var bound []*net.UDPConn

	for i, endpoint := range plan.endpoints {
		ep := endpoint.config
		conn, err := net.ListenUDP(strings.ToLower(ep.Protocol), endpoint.addr)
		if err != nil {
			closeConns(bound)
			return nil, nil, fmt.Errorf("endpoint %d: bind %s: %w", i, ep.LogName(), err)
		}
		if plan.receiveBuffer > 0 {
			if err := setReadBuffer(conn, plan.receiveBuffer); err != nil {
				if plan.receiveBuffer != DefaultReceiveBuffer {
					conn.Close()
					closeConns(bound)
					return nil, nil, fmt.Errorf("endpoint %d: set receive buffer for %s to %d bytes: %w", i, ep.LogName(), plan.receiveBuffer, err)
				}
				bindEvents = append(bindEvents, Event{
					Type:      EventListenerBufferDegraded,
					Endpoint:  ep,
					Requested: plan.receiveBuffer,
					Err:       err,
				})
			}
		}

		bound = append(bound, conn)
		l.endpoints = append(l.endpoints, listenerEndpoint{conn: conn, cfg: ep})
	}

	return l, bindEvents, nil
}

func (l *listener) start(handler func(Datagram)) {
	for i := range l.endpoints {
		ep := l.endpoints[i]
		l.wg.Add(1)
		go l.readLoop(ep, handler)
	}
}

func (l *listener) readLoop(ep listenerEndpoint, handler func(Datagram)) {
	defer l.wg.Done()

	// Keep one extra byte so oversized datagrams are classified by decodeTrap.
	buf := make([]byte, maxDatagramSize+1)
	for {
		n, peer, err := ep.conn.ReadFromUDP(buf)
		if err != nil {
			if l.isClosed() {
				return
			}
			l.reportEvent(Event{Type: EventListenerReadFailed, Endpoint: ep.cfg, Err: err})
			time.Sleep(listenerReadErrorBackoff)
			continue
		}
		var peerIP net.IP
		if peer != nil {
			peerIP = peer.IP
		}
		handler(Datagram{Data: buf[:n], PeerIP: peerIP, Conn: ep.conn, Peer: peer})
	}
}

func (l *listener) isClosed() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.closed
}

func (l *listener) close() {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	for _, ep := range l.endpoints {
		ep.conn.Close()
	}
	l.mu.Unlock()
	l.wg.Wait()
}

func closeConns(conns []*net.UDPConn) {
	for _, c := range conns {
		c.Close()
	}
}

func (l *listener) reportEvent(event Event) {
	if l.report != nil {
		l.report(event)
	}
}
