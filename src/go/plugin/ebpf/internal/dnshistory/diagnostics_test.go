// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

type diagnosticLines chan string

func (d diagnosticLines) Write(p []byte) (int, error) { d <- string(p); return len(p), nil }

func TestHistoryFinalLossReport(t *testing.T) {
	for name, block := range map[string]bool{"delivered": false, "blocked sink": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewIsolated()
				s.queue = make(chan message, 1)
				LaunchTestOwner(t, s, serveIdle)
				r := s.Begin(defaultPolicy())
				r.Record(transaction(time.Now().UnixMicro(), "accepted.example"))
				r.Record(transaction(time.Now().UnixMicro(), "rejected.example"))
				out := make(diagnosticLines)
				go s.supervise(logger.NewWithWriter(out))
				synctest.Wait()
				s.stopAdmission()
				synctest.Wait()
				var err error
				if block {
					err = s.Finalize(t.Context())
				} else {
					select {
					case <-s.done:
						t.Error("finalized before the loss report was written")
					default:
					}
				}
				require.Contains(t, <-out, "queue_rejected=1")
				if block {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.NoError(t, s.Finalize(t.Context()))
				}
			})
		})
	}
}

func TestHistoryWarnsWhenFirstEnableStopsBeforeExposure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := make(diagnosticLines, 4)
		s := NewIsolated()
		// The last receipt was for an absent stream. The pump is waiting
		// for the first open and has not exposed anything to the journal.
		s.ready, s.session = true, 1
		run := s.Begin(defaultPolicy())
		run.Record(transaction(time.Now().UnixMicro(), "waiting.example"))
		go s.diagnostics(logger.NewWithWriter(out), s.done)
		defer close(s.done)
		time.Sleep(31 * time.Second)
		synctest.Wait()
		require.Len(t, out, 1)
		warning := <-out
		require.Contains(t, warning, "pending=1 exposed=0")
		require.Contains(t, warning, "unconfirmed_age=25s")
	})
}

func TestHistoryWarningsWaitForNormalCheckpointAndThrottle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := make(diagnosticLines, 32)
		s := NewIsolated()
		s.ready = true
		s.session = 1
		s.counts = historyCounts{offered: 1, exposed: 1, since: time.Now()}
		go s.diagnostics(logger.NewWithWriter(out), s.done)
		defer close(s.done)
		time.Sleep(20 * time.Second)
		synctest.Wait()
		require.Empty(t, out, "the DNS job can legitimately have a 20 second interval")
		for range 8 {
			s.gate.Lock()
			s.counts.full++
			s.counts.offered++
			s.gate.Unlock()
			time.Sleep(5 * time.Second)
			synctest.Wait()
		}
		require.Len(t, out, 1)
		require.Contains(t, <-out, "queue_rejected=")
		time.Sleep(30 * time.Second)
		synctest.Wait()
		require.Len(t, out, 1)
		require.Contains(t, <-out, "queue_rejected=8")
	})
}
