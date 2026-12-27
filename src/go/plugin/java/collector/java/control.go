// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

type scanResult struct {
	processes []protocol.Process
	err       error
}

// control discovers JVMs and attaches to them one at a time. While the job
// runs, only this loop writes the journal. Slow JVM activation must never block
// status, exports or the next discovery, so both helper calls run in workers.
// The latest scan replaces the queue, while the journal serializes attempts.
func (c *Collector) control(ctx context.Context, j *journal, serveErr <-chan error) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel()
		workers.Wait()
	}()
	scans := make(chan scanResult, 1)
	outcomes := make(chan protocol.AttachResult, 1)
	nextScan := time.NewTimer(0)
	defer nextScan.Stop()
	var pending []protocol.Process
	// inFlight is the instance the helper is attaching to, if any.
	var inFlight string

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serveErr:
			return err
		case <-nextScan.C:
			if ctx.Err() != nil {
				return nil
			}
			workers.Go(func() {
				processes, err := c.helper.discover(ctx)
				scans <- scanResult{
					processes: processes,
					err:       err,
				}
			})
		case scan := <-scans:
			nextScan.Reset(c.scanInterval)
			if scan.err != nil {
				pending = nil
				c.markDiscoveryUnavailable()
				continue
			}
			var err error
			pending, err = c.reconcile(j, scan.processes, inFlight)
			if err != nil {
				return err
			}
		case outcome := <-outcomes:
			if err := c.acknowledge(j, inFlight, outcome); err != nil {
				return err
			}
			inFlight = ""
		}
		if inFlight != "" || len(pending) == 0 || ctx.Err() != nil {
			continue
		}
		req, err := c.dispatch(ctx, j, pending)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if req == nil {
			pending = nil
			continue
		}
		inFlight = req.Instance()
		workers.Go(func() { outcomes <- c.helper.attach(ctx, *req) })
	}
}
