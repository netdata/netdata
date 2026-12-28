// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// receiver holds the port and loads the agents while at least one job needs that.
// A loaded agent knows only this port.
type receiver struct {
	jobs   int
	cancel context.CancelFunc
	work   sync.WaitGroup
}

// joinReceiver opens the receiver for the first job that needs it. Jobs that wait
// for a failing attempt share its result. While an open receiver has stopped, a
// further job fails with the cause.
func (h *Host) joinReceiver() error {
	opening := h.openings.Load()
	h.receiving.Lock()
	defer h.receiving.Unlock()
	if h.receiver != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.receiverErr == nil {
			h.receiver.jobs++
		}
		return h.receiverErr
	}
	if h.openErr != nil && opening != h.openings.Load() {
		return h.openErr
	}
	listener, err := h.openReceiver()
	h.openErr = err
	h.openings.Add(1)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.receiver = &receiver{
		jobs:   1,
		cancel: cancel,
	}
	h.receiver.work.Go(func() { h.receive(ctx, listener) })
	return nil
}

// leaveReceiver closes the receiver with the last job that needs it.
func (h *Host) leaveReceiver() {
	h.receiving.Lock()
	defer h.receiving.Unlock()
	h.receiver.jobs--
	if h.receiver.jobs > 0 {
		return
	}
	h.receiver.cancel()
	h.receiver.work.Wait()
	h.receiver = nil
	h.setReceiverError(nil)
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
	connections := &gate{
		host: h,
	}
	return newAccountListener(listener, lookup, connections.limit, h.noteRefusedConnection), nil
}

// receive serves until ctx ends. It opens the receiver again after a failure, so
// that the jobs can continue.
func (h *Host) receive(ctx context.Context, listener net.Listener) {
	err := h.serve(ctx, listener)
	for ctx.Err() == nil {
		h.setReceiverError(err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(h.sys.Interval):
		}
		if listener, err = h.openReceiver(); err == nil {
			h.setReceiverError(nil)
			h.log.Info("Java exports are received again")
			err = h.serve(ctx, listener)
		}
	}
}

// serve receives exports while the control loop runs. Agents are loaded only
// while the plugin holds the port, so two plugins never load at the same time.
func (h *Host) serve(ctx context.Context, listener net.Listener) error {
	server := h.newReceiverServer()
	serveErr := make(chan error, 1)
	var serving sync.WaitGroup
	serving.Go(func() { serveErr <- server.Serve(listener) })
	defer func() {
		_ = server.Close()
		serving.Wait()
	}()
	return h.control(ctx, serveErr)
}

// setReceiverError reports a changed cause once.
func (h *Host) setReceiverError(err error) {
	h.mu.Lock()
	previous := h.receiverErr
	h.receiverErr = err
	h.mu.Unlock()
	if changed(previous, err) {
		h.log.Errorf("Java exports are not received and no agent is loaded: %v", err)
	}
}

// changed reports whether err is worth a message after the previous one.
func changed(previous, err error) bool {
	return err != nil && (previous == nil || previous.Error() != err.Error())
}
