// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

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
	lookup, err := c.newPeerLookup()
	if err != nil {
		return err
	}
	listener, err := c.listen("tcp4", net.JoinHostPort(protocol.ReceiverHost, strconv.Itoa(protocol.ReceiverPort)))
	if err != nil {
		return fmt.Errorf("open the Java receiver: %w", err)
	}
	// Agents are loaded only while this job holds the port, so two plugins never
	// load at the same time.
	defer listener.Close()
	return c.serve(ctx, newAccountListener(listener, lookup, c.ownsMarkedJVM), ready)
}

// serve receives exports while the control loop runs. Admissions end only
// after the receiver has stopped.
func (c *Collector) serve(ctx context.Context, listener net.Listener, ready func()) error {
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
	return c.control(ctx, serveErr)
}
