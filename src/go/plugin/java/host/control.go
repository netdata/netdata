// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// control attaches to the pending JVMs one at a time. Slow JVM activation must
// never block status, exports or the next list, so the helper runs in a worker.
// The latest list replaces the queue.
func (reg *Registration) control(ctx context.Context, serveErr <-chan error) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	stop := func() {
		cancel()
		workers.Wait()
	}
	defer stop()
	outcomes := make(chan protocol.AttachResult, 1)
	// inFlight is the JVM the helper is attaching to, if any.
	var inFlight procfs.ID

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serveErr:
			stop()
			reg.forget(inFlight)
			return err
		case <-reg.queued:
		case outcome := <-outcomes:
			reg.settle(inFlight, outcome)
			inFlight = procfs.ID{}
		}
		if inFlight != (procfs.ID{}) || ctx.Err() != nil {
			continue
		}
		req := reg.dispatch()
		if req == nil {
			continue
		}
		inFlight = req.ID()
		workers.Go(func() { outcomes <- reg.host.sys.Attach(ctx, *req) })
	}
}
