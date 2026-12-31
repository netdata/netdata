// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/ingest"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

var errNotRunning = errors.New("no running application has these values, so nothing was tested. " +
	"The table Java applications shows the running ones. " +
	"If the application just isn't running at the moment, you can still save")

const detailNotTested = "Netdata could not check the application. Repeat the test. " +
	"If that does not help, look for the reason in the log of Netdata."

// Test tells why a job with this load could not monitor the application, in the words
// of the Function. It assesses the JVMs for a job that is never registered. So it
// cannot load the agent, and the other jobs notice nothing.
func (h *Host) Test(ctx context.Context, app jvm.Application, load Load) error {
	if h.failed() {
		return ErrStopped
	}
	job := newRegistration(h, app, load)
	defer job.cancel()
	next, err := h.examine(job)
	if err != nil || !load.collects() {
		return err
	}
	// The job would fail without the receiver.
	if err := h.joinReceiver(); err != nil {
		return err
	}
	defer h.leaveReceiver()
	for next != nil {
		req := next.request()
		req.Running = next.loads()
		outcome := h.sys.Check(ctx, req)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if outcome.Status == protocol.Unknown {
			outcome.Detail = detailNotTested
		}
		if next.loads() {
			job.tried[next.process.ID] = outcome
		} else {
			job.checked[next.process.ID] = outcome
		}
		if next, err = h.examine(job); err != nil {
			return err
		}
	}
	return nil
}

// examine returns the next JVM that the helper has to check for this job, or why the
// job cannot monitor the application.
func (h *Host) examine(job *Registration) (*task, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.listErr != nil {
		return nil, h.listErr
	}
	jvms := h.replicas[job.application]
	if len(jvms) == 0 {
		return nil, errNotRunning
	}
	if !job.load.collects() {
		return nil, nil
	}
	var exports map[string]ingest.Application
	if reg := h.registrations[job.application]; reg != nil {
		exports = reg.exports(h.sys.Now())
	}
	var next *task
	var obstacle error
	for _, t := range jvms {
		a := h.assessFor(t, job)
		if a.wanted != nothing {
			if next == nil {
				next = &task{
					reg:     job,
					process: t.Process,
					work:    a.wanted,
				}
			}
			continue
		}
		detail := a.detail
		if a.canCollect() || exports[t.ID.String()].Fresh {
			if !a.ends {
				continue
			}
			detail = a.outlook
		}
		err := errors.New(detail)
		if len(jvms) > 1 {
			err = fmt.Errorf("process %d: %w", t.PID, err)
		}
		if job.checked[t.ID].Status != protocol.Ready {
			return nil, err
		}
		// The reason is not this JVM. The one of another JVM says more.
		obstacle = err
	}
	if next != nil {
		return next, nil
	}
	return nil, obstacle
}

// canCollect reports whether the JVM has the agent now, or can have it after a load or
// with the launch option.
func (a *assessment) canCollect() bool {
	switch a.status {
	case statusAttaching, protocol.Attached, protocol.Ready, statusNoOption, statusRestart:
		return true
	default:
		return false
	}
}
