// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

func TestJobReplacementChangesAdmissionsWithoutReloading(t *testing.T) {
	runtime, h := runtimeFixture(t)
	p := h.processes[0]
	writeProcessStat(t, runtime, p, "S")
	first, stop := startFixture(t, runtime, h)
	require.Eventually(t, func() bool {
		rows := applications(first)
		return len(rows) == 1 && rows[0].Status == "Waiting for data"
	}, time.Second, time.Millisecond)
	token := readState(t, runtime).Attempts[p.Instance()].Token
	export := func(c *Collector) int {
		w := httptest.NewRecorder()
		c.handleExport(w, fixtureExport(t, p, token))
		return w.Code
	}
	require.Equal(t, http.StatusOK, export(first))
	stop()
	require.Equal(t, http.StatusUnauthorized, export(first))

	excluded, stop := startFixture(t, runtime, h, p.UID)
	require.Equal(t, http.StatusUnauthorized, export(excluded))
	require.Eventually(t, func() bool {
		rows := applications(excluded)
		return len(rows) == 1 && rows[0].Status == "Excluded" && rows[0].Restart
	}, time.Second, time.Millisecond)
	stop()

	restored, stop := startFixture(t, runtime, h)
	require.Equal(t, http.StatusOK, export(restored))
	stop()
	require.Equal(t, 1, h.count())
}

func TestExcludedJobSkipsPendingCandidate(t *testing.T) {
	runtime, h := runtimeFixture(t)
	p := h.processes[0]
	c := fixtureCollector(runtime, h)
	c.ExcludeUIDs = []uint32{p.UID}
	require.NoError(t, c.Init(t.Context()))
	j, err := openJournal(runtime.StateDir, p.BootID)
	require.NoError(t, err)
	defer j.close()
	req, err := c.dispatch(t.Context(), j, []protocol.Process{p})
	require.NoError(t, err)
	require.Nil(t, req)
	require.Empty(t, j.state.Attempts)
}
