// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// attempts holds the attachments of this plugin run. A refused JVM is tried once
// more after a restart. A marker outlives the plugin and prevents a second load.
type attempts map[procfs.ID]protocol.AttachResult

// control lists the JVMs and attaches to them one at a time. Slow JVM activation
// must never block status, exports or the next list, so the helper runs in a
// worker. The latest list replaces the queue.
func (c *Collector) control(ctx context.Context, serveErr <-chan error) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	outcomes := make(chan protocol.AttachResult, 1)
	nextList := time.NewTimer(0)
	defer nextList.Stop()
	tried := make(attempts)
	var pending []jvm.Process
	// inFlight is the JVM the helper is attaching to, if any.
	var inFlight procfs.ID

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serveErr:
			return err
		case <-nextList.C:
			pending = c.refresh(ctx, tried)
			nextList.Reset(c.listInterval)
		case outcome := <-outcomes:
			c.settle(tried, inFlight, outcome)
			inFlight = procfs.ID{}
		}
		if inFlight != (procfs.ID{}) || ctx.Err() != nil {
			continue
		}
		var req *protocol.AttachRequest
		if req, pending = c.dispatch(tried, pending); req == nil {
			continue
		}
		inFlight = req.ID()
		workers.Go(func() { outcomes <- c.attach(ctx, *req) })
	}
}
