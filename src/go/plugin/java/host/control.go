// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"sync"
)

// control runs the helper for the pending JVMs one at a time. The helper can be slow
// and must never block status, exports or the next list, so it runs in a worker. The
// latest list replaces the queue.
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
			h.run(ctx, next)
			done <- struct{}{}
		})
	}
}

// run ends early with the port or with the job that wants the task.
func (h *Host) run(ctx context.Context, t *task) {
	defer t.reg.running.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(t.reg.ctx, cancel)()
	help := h.sys.Check
	if t.loads() {
		help = h.sys.Attach
	}
	outcome := help(ctx, t.request())
	h.settle(t, outcome, ctx.Err() != nil)
}
