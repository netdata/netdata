// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"sync"
)

// control attaches to the pending JVMs one at a time. Slow JVM activation must
// never block status, exports or the next list, so the helper runs in a worker.
// The latest list replaces the queue.
func (h *Host) control(ctx context.Context, serveErr <-chan error) error {
	ctx, cancel := context.WithCancel(ctx)
	var worker sync.WaitGroup
	defer func() {
		cancel()
		worker.Wait()
	}()
	done := make(chan struct{}, 1)
	busy := false

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serveErr:
			return err
		case <-h.queued:
		case <-done:
			busy = false
		}
		if busy || ctx.Err() != nil {
			continue
		}
		next := h.dispatch()
		if next == nil {
			continue
		}
		busy = true
		worker.Go(func() {
			h.attach(ctx, next)
			done <- struct{}{}
		})
	}
}

// attach ends early with the port or with the job that wants the load.
func (h *Host) attach(ctx context.Context, l *load) {
	defer l.reg.attaching.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(l.reg.ctx, cancel)()
	outcome := h.sys.Attach(ctx, l.request())
	h.settle(l, outcome, ctx.Err() != nil)
}
