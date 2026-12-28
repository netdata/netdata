// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

const (
	// maxReceiverConns and maxAccountConns bound the memory of the receiver. A JVM
	// keeps one connection. The second one leaves room for other accounts.
	maxReceiverConns = 128
	maxAccountConns  = 64
	// spareConns let a JVM connect again before its old connection is closed.
	spareConns = 2
)

// gate knows how many connections each account can have. Any account can connect, so
// only those that run a JVM with the agent get one. Only the listener uses it.
type gate struct {
	host *Host
	// jvms counts the JVMs with the agent by account.
	jvms map[uint32]int
	// expires is when the count is too old in any case.
	expires time.Time
	recount pause
}

// limit returns how many connections the account can have. JVMs can connect before
// a list contains them, so a limit below the wanted number causes a new count.
func (g *gate) limit(account uint32, wanted int) int {
	now := g.host.sys.Now()
	missing := g.known(account) < min(wanted, maxAccountConns)
	if g.recount.over(now) && (missing || !now.Before(g.expires)) {
		g.jvms = g.host.countAgents()
		counted := g.host.sys.Now()
		g.expires = counted.Add(g.host.sys.Interval)
		g.recount.start(now, counted)
	}
	return g.known(account)
}

func (g *gate) known(account uint32) int {
	jvms := g.jvms[account]
	if jvms == 0 {
		return 0
	}
	return min(jvms+spareConns, maxAccountConns)
}

// countAgents counts the JVMs whose exports can be accepted, by account. Without a
// list of the JVMs, those with a marker still count.
func (h *Host) countAgents() map[uint32]int {
	counts := make(map[uint32]int)
	marked, _ := marker.Living(h.sys.ProcDir, h.sys.MarkerDir)
	for _, id := range marked {
		if status, err := procfs.ReadStatus(procfs.Path(h.sys.ProcDir, id.PID, "")); err == nil {
			counts[status.UID]++
		}
	}
	listed, _ := jvm.List(context.Background(), h.sys.ProcDir)
	h.mu.Lock()
	listed = slices.DeleteFunc(listed, func(p jvm.Process) bool {
		return h.collector(p.Application) == nil || slices.Contains(marked, p.ID)
	})
	h.mu.Unlock()
	for _, p := range listed {
		if jvm.ReadAgent(h.sys.ProcDir, p.PID).Running {
			counts[p.UID]++
		}
	}
	return counts
}

// pause keeps work that any client can cause below a tenth of one CPU.
type pause struct{ until time.Time }

func (p *pause) over(now time.Time) bool { return !now.Before(p.until) }

func (p *pause) start(begin, end time.Time) {
	p.until = end.Add(max(time.Second, 9*end.Sub(begin)))
}

// noteRefusedConnection remembers that an account has no connection left, so that
// the Function can explain missing data.
func (h *Host) noteRefusedConnection(account uint32) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.sys.Now()
	for other, refused := range h.crowded {
		if now.Sub(refused) > h.sys.Interval {
			delete(h.crowded, other)
		}
	}
	h.crowded[account] = now
}

// isCrowded reports whether connections of the account were refused lately. The
// caller holds mu.
func (h *Host) isCrowded(account uint32, now time.Time) bool {
	refused, ok := h.crowded[account]
	return ok && now.Sub(refused) <= h.sys.Interval
}
