// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

type diagnosticLines chan string

func (d diagnosticLines) Write(p []byte) (int, error) { d <- string(p); return len(p), nil }

func TestHistoryWarnsWhenFirstEnableStopsBeforeExposure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := make(diagnosticLines, 4)
		s := NewIsolated()
		// The last receipt was for an absent stream. The pump is waiting
		// for the first open and has not exposed anything to the journal.
		s.ready, s.session = true, 1
		run := s.Begin(defaultPolicy())
		run.Record(transaction(time.Now().UnixMicro(), "waiting.example"))
		go s.diagnostics(logger.NewWithWriter(out))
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
		go s.diagnostics(logger.NewWithWriter(out))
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
