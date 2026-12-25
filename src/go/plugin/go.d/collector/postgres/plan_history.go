// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// All jobs share this journal policy. An archive's age is measured from its newest entry.
const (
	planHistoryMaxSize     = 1 << 30
	planHistoryMaxDuration = "90d"
)

// PlanHistory is the plan history stream that every postgres job of the process writes, and the directory the Plan
// History Function reads. As a process service it opens an existing stream at start, so retention runs without new
// events, and closes the stream at shutdown.
type PlanHistory struct {
	*logger.Logger
	root             string // the postgres namespace directory, read by the Function
	dir              string // the stream directory
	host             *eventjournal.HostIdentity
	writer           *eventjournal.SharedWriter[*pgfunc.PlanEvent]
	now              func() time.Time
	reportingFailure atomic.Bool
}

// NewPlanHistory returns the plan history of the process, under the Agent log directory. It opens nothing until the
// first event or Run.
func NewPlanHistory() *PlanHistory {
	return newPlanHistory(
		eventjournal.NamespaceDir(pgfunc.PlanHistoryNamespace),
		eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig),
	)
}

func newPlanHistory(root string, host *eventjournal.HostIdentity) *PlanHistory {
	policy, err := eventjournal.RetentionConfig{
		MaxDuration: new(planHistoryMaxDuration),
	}.Policy(planHistoryMaxSize)
	if err != nil {
		panic("postgres plan history retention: " + err.Error()) // constants
	}
	h := &PlanHistory{
		Logger: logger.New().With("collector", "postgres"),
		root:   root,
		dir:    filepath.Join(root, pgfunc.PlanHistoryOwner),
		host:   host,
		now:    time.Now,
	}
	h.writer = eventjournal.NewSharedWriter(eventjournal.SharedWriterConfig[*pgfunc.PlanEvent]{
		Writer: eventjournal.WriterConfig[*pgfunc.PlanEvent]{
			Dir:     h.dir,
			Source:  pgfunc.PlanHistoryOwner,
			Policy:  policy,
			Encoder: pgfunc.PlanEventEncoder{},
			Name:    "postgres plan history",
			OnFailure: func(err error, lost eventjournal.EntryCounts) {
				h.reportFailure(func() {
					h.Errorf("plan history journal lost %d event(s) and will retry on a later event: %v", lost.Total(), err)
				})
			},
		},
		Host: host.Fresh,
	})
	return h
}

// reportFailure keeps a stalled log destination from delaying service shutdown or journal recovery.
// At most one startup or worker diagnostic can be outstanding.
func (h *PlanHistory) reportFailure(report func()) {
	if !h.reportingFailure.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer h.reportingFailure.Store(false)
		report()
	}()
}

// Run opens an existing stream, then waits for shutdown.
func (h *PlanHistory) Run(ctx context.Context) {
	if err := h.writer.OpenExisting(ctx); err != nil && ctx.Err() == nil && !errors.Is(err, eventjournal.ErrClosed) {
		h.reportFailure(func() { h.Warningf("opening the plan history journal: %v", err) })
	}
	<-ctx.Done()
}

// Finalize closes the stream after writing the queued events.
func (h *PlanHistory) Finalize(context.Context) error {
	return h.writer.Close()
}

// Write queues one event of a job. It returns eventjournal.ErrClosed after shutdown.
func (h *PlanHistory) Write(ctx context.Context, job string, ev pgfunc.PlanEvent) error {
	ev.Job = job
	ev.Time = h.now()
	if host, err := h.host.CachedFallback(); err == nil {
		ev.MonotonicUsec = int64(host.MonotonicUsec())
	}
	return h.writer.Write(ctx, &ev)
}

// Available reports whether the Plan Changes stream directory exists.
func (h *PlanHistory) Available() bool {
	info, err := os.Stat(h.dir)
	return err == nil && info.IsDir()
}
