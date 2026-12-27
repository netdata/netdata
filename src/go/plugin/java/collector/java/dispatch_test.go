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
	c.Include = "!" + p.Application + " *"
	require.NoError(t, c.Init(t.Context()))
	j := openTestJournal(t, runtime)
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
			c := fixtureCollector(runtime, h)
			p := h.processes[0]
			j := openTestJournal(t, runtime)
			outcome := protocol.AttachResult{
				Status: protocol.Blocked,
				Detail: detail,
			}
			req := completeAttempt(t, c, j, h.processes, outcome)
			require.Equal(t, p.Instance(), req.Instance())

			pending, err := c.reconcile(j, h.processes, "")
			require.NoError(t, err)
			require.Empty(t, pending)
			// A stale queue must not turn a refusal into a second attempt.
			repeat, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.Nil(t, repeat)
			require.Empty(t, c.credentials)
			state, err := readJournal(runtime.StateDir, testBootID)
			require.NoError(t, err)
			require.Equal(t, attempt{
				Process: p,
				Token:   req.Token,
				Status:  outcome.Status,
				Detail:  detail,
			}, state.Attempts[p.Instance()])
		})
	}
}
