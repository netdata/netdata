// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// planCaptureWarnEvery limits the warnings of failed capture rounds and statements.
const planCaptureWarnEvery = time.Hour

// Run captures plans for plan history when the job turns it on: one round after each statement ranking, away from
// metrics collection. Without capture it only waits for shutdown.
func (c *Collector) Run(ctx context.Context, ready func()) error {
	ready()
	if c.planCapture == nil {
		<-ctx.Done()
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case stmts := <-c.captureQueue:
			c.captureRound(ctx, stmts)
		}
	}
}

// queueCapture hands the ranked statements to the capture loop. The queue holds one round: a newer ranking replaces
// a round that has not started.
func (c *Collector) queueCapture(keys []statementKey) {
	if c.planCapture == nil {
		return
	}
	stmts := make([]pgfunc.CaptureStatement, len(keys))
	for i, key := range keys {
		stmts[i] = pgfunc.CaptureStatement{
			DatabaseOID: key.dbid,
			RoleOID:     key.userid,
			QueryID:     key.queryid,
		}
	}
	select {
	case <-c.captureQueue:
	default:
	}
	select {
	case c.captureQueue <- stmts:
	default:
	}
}

// captureRound runs one capture round. A panic stays in the round: the job keeps collecting metrics.
func (c *Collector) captureRound(ctx context.Context, stmts []pgfunc.CaptureStatement) {
	defer func() {
		if r := recover(); r != nil {
			c.Limit("postgres:plan_capture_panic", 1, planCaptureWarnEvery).Errorf("plan capture: round failed: %v", r)
		}
	}()
	write := func(ev pgfunc.PlanEvent) error {
		err := c.planHistory.Write(ctx, c.Name, ev)
		if err != nil && !errors.Is(err, eventjournal.ErrClosed) {
			c.Limit("postgres:plan_history_write", 1, planCaptureWarnEvery).
				Warningf("plan history: writing an event: %v", err)
		}
		return err
	}
	round, err := c.planCapture.Round(ctx, c.now(), stmts, write)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		c.Limit("postgres:plan_capture", 1, planCaptureWarnEvery).Warningf("plan capture: %v", err)
	}
	if round.Skipped != "" {
		c.Debugf("plan capture: round skipped: %s", round.Skipped)
	}
	// Planning reports only statuses: server messages about a statement can hold its literals. A statement that
	// Netdata does not explain (400) is expected, such as an UPDATE among the charted statements.
	if msg := captureFailures(round.Failed); msg != "" {
		c.Limit("postgres:plan_capture_statements", 1, planCaptureWarnEvery).Warningf("plan capture: %s", msg)
	}
	if n := round.Failed[400]; n > 0 {
		c.Debugf("plan capture: %d statements not explained", n)
	}
}

// captureFailures describes the failed statements of a round, except those Netdata does not explain.
func captureFailures(failed map[int]int) string {
	var parts []string
	for _, status := range slices.Sorted(maps.Keys(failed)) {
		if status != 400 {
			parts = append(parts, fmt.Sprintf("%d with status %d", failed[status], status))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "statements failed (" + strings.Join(parts, ", ") + "); each retries after a growing number of rounds"
}
