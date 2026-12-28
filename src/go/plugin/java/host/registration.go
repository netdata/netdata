// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// attempts holds the attachments of one registration. A refused JVM is tried once
// more after a change of the job. A marker outlives the plugin and prevents a
// second load.
type attempts map[procfs.ID]protocol.AttachResult

// Registration is the monitoring for one job. Everything that must end with the
// job belongs to it.
type Registration struct {
	host *Host
	// selects reports whether the job monitors this application.
	selects func(application string) bool
	cancel  context.CancelFunc
	// work is the goroutine that holds the port and loads the agents.
	work sync.WaitGroup
	// queued announces a new queue.
	queued chan struct{}

	// The host's loads guards these.
	tried   attempts
	pending []jvm.Process

	// The host's mu guards these.
	ingress *ingest.Store
	// ended names the JVMs whose admission has ended since the last Collect.
	ended []string
}

func newRegistration(h *Host, selects func(application string) bool) *Registration {
	return &Registration{
		host:    h,
		selects: selects,
		queued:  make(chan struct{}, 1),
		tried:   make(attempts),
		ingress: ingest.New(),
	}
}

// Register opens the receiver and monitors the applications that selects accepts.
// It fails without any effect when the receiver cannot work.
func (h *Host) Register(selects func(application string) bool) (*Registration, error) {
	if h.failed() {
		return nil, ErrStopped
	}
	if !h.taken.CompareAndSwap(false, true) {
		return nil, errors.New("another job already monitors Java applications")
	}
	// mu stays free, because this takes seconds on a host that drops local connections.
	listener, err := h.openReceiver()
	if err != nil {
		h.taken.Store(false)
		return nil, err
	}
	reg := newRegistration(h, selects)
	ctx, cancel := context.WithCancel(context.Background())
	reg.cancel = cancel
	h.mu.Lock()
	h.registration = reg
	h.mu.Unlock()
	reg.work.Go(func() { reg.receive(ctx, listener) })
	h.requestList()
	return reg, nil
}

// Wait returns nil when ctx ends and ErrStopped when the host part ends first.
func (reg *Registration) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return nil
	case <-reg.host.stopped:
		return ErrStopped
	}
}

// Collect takes the exports since the last call. ended names the JVMs whose
// monitoring has ended since then. One that is monitored again starts anew.
func (reg *Registration) Collect() (apps []ingest.Application, ended []string) {
	h := reg.host
	h.mu.Lock()
	defer h.mu.Unlock()
	ended, reg.ended = reg.ended, nil
	return reg.ingress.Collect(h.sys.Now(), SourceMaxAge), ended
}

// Withdraw stops the loads and closes the receiver before it returns. The host
// part keeps listing the JVMs.
func (reg *Registration) Withdraw() {
	reg.cancel()
	reg.work.Wait()
	h := reg.host
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, instance := range reg.ingress.Instances() {
		reg.revoke(instance)
	}
	for id, t := range h.targets {
		h.targets[id] = unmonitored(t.Process, t.MayBeLoaded)
	}
	h.registration = nil
	h.taken.Store(false)
	h.requestList()
}

// revoke refuses further exports of a JVM. The caller holds mu.
func (reg *Registration) revoke(instance string) {
	reg.ingress.Remove(instance)
	reg.ended = append(reg.ended, instance)
}

func (h *Host) openReceiver() (net.Listener, error) {
	lookup, err := h.sys.NewPeerLookup()
	if err != nil {
		return nil, err
	}
	listener, err := h.sys.Listen("tcp4", net.JoinHostPort(protocol.ReceiverHost, strconv.Itoa(protocol.ReceiverPort)))
	if err != nil {
		return nil, fmt.Errorf("open the Java receiver: %w", err)
	}
	return newAccountListener(listener, lookup, h.ownsMarkedJVM), nil
}

// receive serves until ctx ends. It opens the receiver again after a failure, so
// that the job can continue.
func (reg *Registration) receive(ctx context.Context, listener net.Listener) {
	h := reg.host
	err := reg.serve(ctx, listener)
	var reported string
	for ctx.Err() == nil {
		if cause := err.Error(); cause != reported {
			h.log.Errorf("Java exports are not received and no agent is loaded: %v", err)
			reported = cause
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(h.sys.Interval):
		}
		if listener, err = h.openReceiver(); err == nil {
			h.log.Info("Java exports are received again")
			reported = ""
			err = reg.serve(ctx, listener)
		}
	}
}

// serve receives exports while the control loop runs. Agents are loaded only
// while the plugin holds the port, so two plugins never load at the same time.
func (reg *Registration) serve(ctx context.Context, listener net.Listener) error {
	server := reg.newReceiverServer()
	serveErr := make(chan error, 1)
	var serving sync.WaitGroup
	serving.Go(func() { serveErr <- server.Serve(listener) })
	defer func() {
		_ = server.Close()
		serving.Wait()
	}()
	return reg.control(ctx, serveErr)
}
