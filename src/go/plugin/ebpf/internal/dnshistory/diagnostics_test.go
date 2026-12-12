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
