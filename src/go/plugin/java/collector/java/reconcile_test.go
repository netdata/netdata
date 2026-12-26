// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestMissingScanAndRetirement(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.LiveInstrumentation = true
	j, err := openJournal(runtime.StateDir, testBootID)
	require.NoError(t, err)
	defer j.close()
	p := h.processes[0]
	pending, err := c.reconcile(j, h.processes, "")
	require.NoError(t, err)
	req, err := c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req)
	require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Attached}))
	dir := filepath.Join(runtime.ProcDir, "42")
	require.NoError(t, os.MkdirAll(dir, 0700))
	for _, tc := range []struct {
		stat   string
		retire bool
	}{
		{"unreadable stat", false}, {"42 (java) S " + strings.Repeat("0 ", 18) + "9876", false},
		{"42 (java) Z " + strings.Repeat("0 ", 18) + "9876", true},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(tc.stat), 0600))
		_, err = c.reconcile(j, nil, "")
		require.NoError(t, err)
		assert.Equal(t, tc.retire, len(c.credentials) == 0)
		assert.Equal(t, tc.retire, len(j.state.Attempts) == 0)
		assert.Equal(t, tc.retire, len(applications(c)) == 0)
	}
}

func TestDiscoveryConfirmsPIDReuseWhenLocalStatIsUnreadable(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := fixtureCollector(runtime, h)
	old := h.processes[0]
	j, err := openJournal(runtime.StateDir, old.BootID)
	require.NoError(t, err)
	defer j.close()

	// Occupy all but one slot with existing loads, then admit the original JVM.
	var peers []protocol.Process
	for i := 1; i < maxProducers; i++ {
		p := old
		p.PID += i
		p.PriorLoad = true
		peers = append(peers, p)
	}
	scan := func(p protocol.Process, active string) []protocol.Process {
		t.Helper()
		pending, err := c.reconcile(j, append(peers, p), active)
		require.NoError(t, err)
		return pending
	}
	req, err := c.dispatch(t.Context(), j, scan(old, ""))
	require.NoError(t, err)
	require.NotNil(t, req)
	require.Len(t, c.credentials, 1)

	// A directory in place of stat prevents even root from reading local birth ticks.
	require.NoError(t, os.MkdirAll(filepath.Join(runtime.ProcDir, strconv.Itoa(old.PID), "stat"), 0700))
	next := old
	next.StartTime++
	scan(next, old.Instance())
	_, active := j.state.Attempts[old.Instance()]
	require.True(t, active, "keep an in-flight attempt until acknowledgement")
	require.NoError(t, c.acknowledge(j, old.Instance(), protocol.AttachResult{Status: protocol.Attached}))

	pending := scan(next, "")
	_, retained := readState(t, runtime).Attempts[old.Instance()]
	require.False(t, retained)
	require.NotContains(t, c.targets, old.Instance())
	require.Empty(t, c.credentials)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req, "the replacement must be able to use the released slot")
	require.Equal(t, next.Instance(), req.Instance())
}

func TestRetainAdmissionWithoutConfirmedPIDReuse(t *testing.T) {
	for name, observation := range map[string]struct {
		markerOnly bool
	}{
		"earlier scan":                         {},
		"later marker without process details": {markerOnly: true},
	} {
		t.Run(name, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			c := fixtureCollector(runtime, h)
			p := h.processes[0]
			j, err := openJournal(runtime.StateDir, p.BootID)
			require.NoError(t, err)
			defer j.close()
			req, err := c.dispatch(t.Context(), j, h.processes)
			require.NoError(t, err)
			require.NotNil(t, req)
			require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Attached}))
			require.NoError(t, os.MkdirAll(filepath.Join(runtime.ProcDir, strconv.Itoa(p.PID), "stat"), 0700))
			other := p
			if observation.markerOnly {
				other.StartTime++
				other.Application, other.PriorLoad = "", true
			} else {
				other.StartTime--
			}
			_, err = c.reconcile(j, []protocol.Process{other}, "")
			require.NoError(t, err)
			require.Equal(t, protocol.Attached, j.state.Attempts[p.Instance()].Status)
			require.Len(t, c.credentials, 1)
			require.Equal(t, "Unverified", c.targets[p.Instance()].Status)
		})
	}
}

func TestLostJournalRecoversMarkersBeforeDispatch(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.LiveInstrumentation = true
	j, err := openJournal(runtime.StateDir, testBootID)
	require.NoError(t, err)
	defer j.close()
	// The first candidate has no marker. All prior attempts sort after it.
	found := h.processes
	for i := range maxProducers {
		p := h.processes[0]
		p.PID += i + 1
		p.PriorLoad = true
		if i == 0 {
			p.Eligible, p.Reason = false, "Java executable has been replaced"
		}
		writeProcessStat(t, runtime, p, "S")
		found = append(found, p)
	}
	pending, err := c.reconcile(j, found, "")
	require.NoError(t, err)
	req, err := c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	assert.True(t, req == nil, "all producer slots are occupied by possible loads")
	assert.Zero(t, len(c.credentials))
	rows := applications(c)
	require.Len(t, rows, maxProducers+1)
	assert.Equal(t, "Deferred", rows[0].Status)
	assert.False(t, rows[0].Restart)
	for _, row := range rows[1:] {
		assert.True(t, row.Restart)
	}
	s, err := readJournal(runtime.StateDir)
	require.NoError(t, err)
	require.Equal(t, maxProducers, len(s.Attempts))
	for _, a := range s.Attempts {
		assert.Empty(t, a.Token)
	}
	// A later partial discovery must not free a slot or issue credentials.
	pending, err = c.reconcile(j, h.processes, "")
	require.NoError(t, err)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	assert.True(t, req == nil)
	assert.Zero(t, len(c.credentials))
	// A confirmed exit permits exactly the unmarked candidate.
	writeProcessStat(t, runtime, found[1], "Z")
	pending, err = c.reconcile(j, h.processes, "")
	require.NoError(t, err)
	req, err = c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req)
	assert.Equal(t, found[0].PID, req.PID)
}

func TestMarkerPreservesKnownOutcomes(t *testing.T) {
	for _, outcome := range []string{protocol.Attached, protocol.Unknown} {
		t.Run(outcome, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			c := New(runtime)
			c.LiveInstrumentation = true
			j, err := openJournal(runtime.StateDir, testBootID)
			require.NoError(t, err)
			defer j.close()
			pending, err := c.reconcile(j, h.processes, "")
			require.NoError(t, err)
			req, err := c.dispatch(t.Context(), j, pending)
			require.NoError(t, err)
			require.NotNil(t, req)
			require.NoError(t, c.acknowledge(j, req.Instance(), protocol.AttachResult{Status: outcome}))
			p := h.processes[0]
			p.PriorLoad = true
			marker := protocol.Process{PID: p.PID, StartTime: p.StartTime, BootID: p.BootID, PriorLoad: true}
			for _, scan := range []protocol.Process{marker, p} {
				pending, err = c.reconcile(j, []protocol.Process{scan}, "")
				require.NoError(t, err)
				assert.Empty(t, pending)
				rows := applications(c)
				require.Len(t, rows, 1)
				assert.Equal(t, p.Application, rows[0].Name)
				assert.Equal(t, outcome != protocol.Blocked, rows[0].Restart)
				assert.Equal(t, outcome != protocol.Blocked, len(c.credentials) == 1)
				assert.Equal(t, outcome, j.state.Attempts[p.Instance()].Status)
			}
		})
	}
}

func TestPriorLoadOverridesEarlierRefusal(t *testing.T) {
	for _, partial := range []bool{false, true} {
		runtime, h := runtimeFixture(t)
		c := New(runtime)
		c.LiveInstrumentation = true
		j, err := openJournal(runtime.StateDir, testBootID)
		require.NoError(t, err)
		t.Cleanup(j.close)
		p := h.processes[0]
		req, err := c.dispatch(t.Context(), j, []protocol.Process{p})
		require.NoError(t, err)
		require.NotNil(t, req)
		require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Blocked}))
		// A second state directory loaded the JVM after our original refusal.
		if partial {
			p = protocol.Process{BootID: p.BootID, PID: p.PID, StartTime: p.StartTime}
		}
		p.PriorLoad = true
		pending, err := c.reconcile(j, []protocol.Process{p}, "")
		require.NoError(t, err)
		require.Empty(t, pending)
		after, err := readJournal(runtime.StateDir)
		require.NoError(t, err)
		a := after.Attempts[p.Instance()]
		assert.Empty(t, a.Token)
		assert.Equal(t, protocol.Unknown, a.Status)
		assert.True(t, applications(c)[0].Restart)
		assert.Empty(t, c.credentials)
	}
}

func TestMarkerRecoveryAtAttemptLimit(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.LiveInstrumentation = true
	j, err := openJournal(runtime.StateDir, testBootID)
	require.NoError(t, err)
	defer j.close()
	var found []protocol.Process
	for i := range maxAttempts {
		p := h.processes[0]
		p.PID += i
		token, err := newToken()
		require.NoError(t, err)
		j.state.Attempts[p.Instance()] = attempt{Process: p, Token: token, Status: protocol.Blocked}
		found = append(found, p)
	}
	require.NoError(t, j.save())
	extra := h.processes[0]
	extra.PID += maxAttempts
	extra.PriorLoad = true
	_, err = c.reconcile(j, append(found, extra), "")
	require.NoError(t, err)
	after, err := readJournal(runtime.StateDir)
	require.NoError(t, err)
	assert.True(t, after.Attempts[extra.Instance()].Process.PriorLoad)
	candidate := extra
	candidate.PID++
	candidate.PriorLoad = false
	req, err := c.dispatch(t.Context(), j, []protocol.Process{candidate})
	require.NoError(t, err)
	assert.Nil(t, req)
}
