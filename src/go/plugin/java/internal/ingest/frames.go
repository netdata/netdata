// SPDX-License-Identifier: GPL-3.0-or-later

package ingest

import "time"

const (
	// maxPending is enough for two exports that arrive between two collections while another one waits. An
	// older one would be too old for the charts. More than that means that collections have not run.
	maxPending = 3

	// The JVM exports every second, but not exactly. Growth over a distance between these two is that of one second.
	minSecond = 500 * time.Millisecond
	maxSecond = 1500 * time.Millisecond
	// maxTwoSeconds is the longest distance that counts as two seconds.
	maxTwoSeconds = 2500 * time.Millisecond
)

// A frame keeps the HTTP growth and the gauges from one JVM export
// together even when two exports arrive between collector ticks.
type frame struct {
	growth *httpGrowth
	active *int64
	pools  []Pool
	// stamp is the time of the gauges.
	stamp uint64
}

func (f frame) hasGauges() bool { return f.active != nil || len(f.pools) > 0 }

func (f frame) empty() bool { return f.growth == nil && !f.hasGauges() }

// ready reports whether a chart can show the frame now. Growth over a small part of a
// second is no rate, and growth that is too old belongs to a second that has passed.
func (f frame) ready(now time.Time, limit time.Duration) bool {
	if f.growth != nil {
		return f.growth.distance() >= minSecond && current(f.growth.to, now, limit)
	}
	return current(f.stamp, now, limit)
}

// join adds the next frame. No count gets lost, and the gauges are those of the later export.
func (f frame) join(next frame) frame {
	next.growth = f.growth.join(next.growth)
	if !next.hasGauges() {
		next.active, next.pools, next.stamp = f.active, f.pools, f.stamp
	}
	return next
}

// completes reports whether two growths need fewer seconds of the charts together than apart. The JVM exports at fixed
// times, so a late export is followed by the next one after a part of a second. Together they are one or two seconds.
func (g *httpGrowth) completes(next *httpGrowth) bool {
	if g == nil || next == nil || g.to != next.from {
		return false
	}
	both := g.distance() + next.distance()
	return both < maxSecond || both < maxTwoSeconds && max(g.distance(), next.distance()) >= maxSecond
}

// enqueue keeps the frame until collection takes it.
func (a *appState) enqueue(f frame) {
	if f.empty() {
		return
	}
	n := len(a.pending)
	if n > 0 && a.pending[n-1].growth.completes(f.growth) {
		a.pending[n-1] = a.pending[n-1].join(f)
		return
	}
	if n == maxPending {
		a.joinOldest()
	}
	a.pending = append(a.pending, f)
}

func (a *appState) joinOldest() {
	a.pending[1] = a.pending[0].join(a.pending[1])
	a.pending = a.pending[1:]
}

// collectFrame moves the oldest publishable frame into app.
func (a *appState) collectFrame(app *Application, now time.Time, maxAge time.Duration) {
	limit := min(maxDelay, maxAge)
	if rest := a.rest; rest != nil {
		a.rest = nil
		if rest.ready(now, limit) {
			app.Interval = rest.growth.interval(2)
			app.setGauges(*rest, now, limit)
			return
		}
	}
	for len(a.pending) > 1 && !a.pending[0].ready(now, limit) {
		a.joinOldest()
	}
	if len(a.pending) == 0 {
		return
	}
	f := a.pending[0]
	if app.HTTPBoundary && f.growth != nil {
		if a.resumePools {
			app.PoolSamples = f.pools
		}
		return
	}
	a.pending = a.pending[1:]
	switch {
	case !f.ready(now, limit):
		// The growth waits for the next export.
		a.enqueue(frame{growth: f.growth})
	case f.growth == nil:
	case f.growth.distance() < maxSecond:
		app.Interval = f.growth.interval(1)
	case f.growth.distance() < maxTwoSeconds && f.ready(now.Add(time.Second), limit):
		// The first of the two seconds has passed without data. This one and the next stand for them, so
		// nothing is missing. The gauges belong to the end.
		app.Interval = f.growth.interval(2)
		a.rest = &f
		return
	default:
		app.Interval = f.growth.interval(f.growth.distance().Seconds())
	}
	app.setGauges(f, now, limit)
}

// setGauges takes the gauges of the frame unless they are too old.
func (app *Application) setGauges(f frame, now time.Time, limit time.Duration) {
	if current(f.stamp, now, limit) {
		app.ActiveRequests, app.PoolSamples = f.active, f.pools
	}
}
