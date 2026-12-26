// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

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

func TestVersionRefusalSurvivesRediscovery(t *testing.T) {
	for name, detail := range map[string]string{
		"stack":   "Unsupported Spring Boot, Tomcat or HikariCP application",
		"runtime": "Unsupported JVM version or vendor",
	} {
		t.Run(name, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			c := New(runtime)
			c.LiveInstrumentation = true
			p := h.processes[0]
			j, err := openJournal(runtime.StateDir, p.BootID)
			require.NoError(t, err)
			defer j.close()
			req, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.NotNil(t, req)
			outcome := protocol.AttachResult{Status: protocol.Blocked, Detail: detail}
			require.NoError(t, c.acknowledge(j, p.Instance(), outcome))

			pending, err := c.reconcile(j, h.processes, "")
			require.NoError(t, err)
			require.Empty(t, pending)
			// A stale queue must not turn a refusal into a second attempt.
			repeat, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.Nil(t, repeat)
			require.Empty(t, c.credentials)
			state, err := readJournal(runtime.StateDir)
			require.NoError(t, err)
			require.Equal(t, attempt{
				Process: p, Token: req.Token, Status: outcome.Status, Detail: detail,
			}, state.Attempts[p.Instance()])
		})
	}
}
