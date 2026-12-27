// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"sync"

	"golang.org/x/net/netutil"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

const maxReceiverConns = 16

func (c *Collector) run(ctx context.Context, ready func()) error {
	if c.isTerminal() {
		return errors.New("interactive Java attachment is disabled")
	}
	if !c.LiveInstrumentation {
		ready()
		<-ctx.Done()
		return nil
	}
	if ctx.Err() != nil {
		return nil
	}
	bootID, err := procfs.BootID(c.runtime.ProcDir)
	if err != nil {
		return err
	}
	j, err := openJournal(c.runtime.StateDir, bootID)
	if err != nil {
		return err
	}
	defer j.close()
	listener, err := c.listenReceiver(j.state)
	if err != nil {
		return err
	}
	defer listener.Close()
	// An existing producer can reconnect immediately. Restore ownership
	// before serving even if the first privileged scan fails or stalls.
	if err := c.restoreAdmissions(j); err != nil {
		return err
	}
	return c.serve(ctx, j, listener, ready)
}

// listenReceiver binds the address and certificate that running producers already use.
func (c *Collector) listenReceiver(s persistentState) (net.Listener, error) {
	pair, err := s.Receiver.keyPair()
	if err != nil {
		return nil, err
	}
	listener, err := c.listen("tcp4", fmt.Sprintf("%s:%d", protocol.ReceiverHost, s.Port))
	if err != nil {
		return nil, fmt.Errorf("bind persisted Java receiver: %w", err)
	}
	return tls.NewListener(netutil.LimitListener(listener, maxReceiverConns), &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{pair},
	}), nil
}

func (c *Collector) restoreAdmissions(j *journal) error {
	if _, err := c.reconcile(j, nil, ""); err != nil {
		return err
	}
	for _, a := range j.state.Attempts {
		c.restore(a)
	}
	return nil
}

// serve receives exports while the control loop runs. Admissions end only
// after the receiver has stopped.
func (c *Collector) serve(ctx context.Context, j *journal, listener net.Listener, ready func()) error {
	server := c.newReceiverServer()
	serveErr := make(chan error, 1)
	var serving sync.WaitGroup
	serving.Go(func() { serveErr <- server.Serve(listener) })
	defer func() {
		_ = server.Close()
		serving.Wait()
		c.release()
	}()
	ready()
	return c.control(ctx, j, serveErr)
}
