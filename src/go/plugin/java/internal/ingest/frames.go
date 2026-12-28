// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import "time"

// A frame keeps the HTTP interval and pool snapshot from one JVM export
// together even when two exports arrive between collector ticks.
type frame struct {
	interval  *Interval
	pools     []Pool
	poolStamp uint64
	// deferred is set once a collection has left the frame in the queue.
	deferred bool
}

func (f frame) empty() bool { return f.interval == nil && len(f.pools) == 0 }

// enqueue holds up to two exports until collection takes them.
func (a *appState) enqueue(f frame, now time.Time) {
	if f.empty() {
		return
	}
	if !a.pending[1].empty() {
		// An expired baseline must not displace a still-current first error.
		if old := a.dropLate(a.pop(), now, exportWindow); !old.empty() {
			// More than two fresh exports exceed the one-second cadence.
			newer := a.dropLate(a.pop(), now, exportWindow)
			if old.interval != nil || newer.interval != nil {
				a.http.reason = "HTTP backlog dropped"
			}
			if len(old.pools) > 0 || len(newer.pools) > 0 {
				a.pools.reason = "Pool backlog dropped"
			}
		}
	}
	if a.pending[0].empty() {
		a.pending[0] = f
	} else {
		a.pending[1] = f
	}
}

func (a *appState) pop() frame {
	f := a.pending[0]
	a.pending[0], a.pending[1] = a.pending[1], frame{}
	return f
}

// dropLate removes the signals of a frame that are too old to publish.
func (a *appState) dropLate(f frame, now time.Time, maxAge time.Duration) frame {
	if f.interval != nil && !current(f.interval.stamp, now, maxAge) {
		f.interval = nil
		a.http.reason = "Late HTTP interval omitted"
	}
	if len(f.pools) > 0 && !current(f.poolStamp, now, maxAge) {
		f.pools = nil
		a.pools.reason = "Late pool snapshot omitted"
	}
	return f
}

// collectFrame moves the oldest publishable frame into app.
func (a *appState) collectFrame(app *Application, now time.Time, maxAge time.Duration) {
	// A restore boundary can hold both frames. Filter each signal before
	// granting anything left in the queue one extra tick, just once.
	for i, f := range a.pending {
		if f.empty() {
			break
		}
		limit := exportWindow
		if f.deferred {
			limit += time.Second
		}
		f = a.dropLate(f, now, min(limit, maxAge))
		f.deferred = true
		a.pending[i] = f
	}
	if a.pending[0].empty() {
		a.pop()
	}
	if app.HTTPBoundary && a.pending[0].interval != nil {
		if a.resumePools {
			app.PoolSamples = a.pending[0].pools
		}
		return
	}
	f := a.pop()
	app.Interval, app.PoolSamples = f.interval, f.pools
}
