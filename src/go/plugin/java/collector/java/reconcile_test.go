// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestRefreshDescribesJVM(t *testing.T) {
	outcome := func(status string) protocol.AttachResult {
		return protocol.AttachResult{
			Status: status,
			Detail: "helper",
		}
	}
	for name, test := range map[string]struct {
		marked  bool
		agent   bool
		attempt protocol.AttachResult
		change  func(*host, *Collector)

		status   string
		detail   string
		restart  bool
		admitted bool
		pending  bool
	}{
		"new":                       {status: statusQueued, pending: true},
		"loaded before the restart": {marked: true, agent: true, status: protocol.Attached, restart: true, admitted: true},
		"marker without agent":      {marked: true, status: protocol.Unknown, detail: detailPriorLoad, restart: true, admitted: true},
		"agent without marker":      {agent: true, status: protocol.Unknown, detail: detailPriorLoad, restart: true, admitted: true},
		"loading":                   {attempt: outcome(statusAttaching), status: statusAttaching, detail: "helper", restart: true, admitted: true},
		"loaded in this run":        {marked: true, agent: true, attempt: outcome(protocol.Attached), status: protocol.Attached, detail: "helper", restart: true, admitted: true},
		"marker removed after a load": {
			agent: true, attempt: outcome(protocol.Attached),
			status: protocol.Unknown, detail: detailPriorLoad, restart: true, admitted: true,
		},
		"marker and agent thread gone after a load": {
			attempt: outcome(protocol.Attached),
			status:  protocol.Unknown, detail: detailPriorLoad, restart: true, admitted: true,
		},
		"marker removed after an unconfirmed load": {
			agent: true, attempt: outcome(protocol.Unknown),
			status: protocol.Unknown, detail: detailPriorLoad, restart: true, admitted: true,
		},
		"unconfirmed":          {marked: true, attempt: outcome(protocol.Unknown), status: protocol.Unknown, detail: "helper", restart: true, admitted: true},
		"helper did not start": {attempt: outcome(protocol.Unknown), status: protocol.Unknown, detail: "helper"},
		"refused":              {attempt: outcome(protocol.Blocked), status: protocol.Blocked, detail: "helper"},
		"loaded by another installation after a refusal": {
			marked: true, agent: true, attempt: outcome(protocol.Blocked),
			status: protocol.Attached, restart: true, admitted: true,
		},
		"excluded": {
			change: func(_ *host, c *Collector) { c.Include = "!" + testApplication + " *" },
			status: statusExcluded, detail: detailExcluded,
		},
		"excluded after a load": {
			marked: true, agent: true,
			change: func(_ *host, c *Collector) { c.Include = "!" + testApplication + " *" },
			status: statusExcluded, detail: detailExcluded, restart: true,
		},
		"excluded after a load and without its marker": {
			attempt: outcome(protocol.Attached),
			change:  func(_ *host, c *Collector) { c.Include = "!" + testApplication + " *" },
			status:  statusExcluded, detail: detailExcluded, restart: true,
		},
		"unsupported": {
			marked: true, agent: true,
			change: func(h *host, _ *Collector) { h.proc.WriteOf(h.jvm.PID, "status", fakeproc.Status(0, 0)) },
			status: statusUnsupported, detail: "Root-owned JVMs are unsupported", restart: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			c := h.collector()
			if test.marked {
				h.mark(h.jvm.ID)
			}
			if test.agent {
				h.proc.StartAgent(h.jvm.PID)
			}
			if test.change != nil {
				test.change(h, c)
			}
			require.NoError(t, c.Init(t.Context()))
			tried := make(attempts)
			if test.attempt.Status != "" {
				tried[h.jvm.ID] = test.attempt
			}
			pending := c.refresh(t.Context(), tried)

			require.Len(t, c.targets, 1)
			got := c.targets[h.jvm.ID]
			assert.Equal(t, targetState{
				Process:     got.Process,
				Status:      test.status,
				Detail:      test.detail,
				MayBeLoaded: test.restart,
			}, got)
			assert.Equal(t, h.jvm.ID, got.ID)
			assert.Equal(t, test.admitted, c.ingress.Admitted(testInstance))
			if test.pending {
				assert.Equal(t, []jvm.Process{h.jvm}, pending)
			} else {
				assert.Empty(t, pending)
			}
		})
	}
}

func TestMissingJVMKeepsAdmissionUntilExit(t *testing.T) {
	h := newHost(t)
	h.load(h.jvm.ID)
	c := h.collector()
	tried := make(attempts)
	require.Empty(t, c.refresh(t.Context(), tried))

	// Still running, but not recognizable as a JVM.
	h.proc.WriteOf(h.jvm.PID, "comm", "renamed\n")
	require.Empty(t, c.refresh(t.Context(), tried))
	assert.Equal(t, targetState{
		Process:     h.jvm,
		Status:      statusUnverified,
		Detail:      detailMissing,
		MayBeLoaded: true,
	}, c.targets[h.jvm.ID])
	assert.True(t, c.ingress.Admitted(testInstance))

	// A failed list proves nothing.
	h.proc.Remove(h.jvm.PID)
	h.proc.Remove(1)
	require.Empty(t, c.refresh(t.Context(), tried))
	assert.True(t, c.ingress.Admitted(testInstance))

	h.proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	require.Empty(t, c.refresh(t.Context(), tried))
	assert.Empty(t, c.targets)
	assert.Empty(t, c.ingress.Instances())
}

func TestMarkedProcessThatWasNeverListed(t *testing.T) {
	h := newHost(t)
	h.load(h.jvm.ID)
	h.proc.WriteOf(h.jvm.PID, "comm", "renamed\n")
	for include, want := range map[string]targetState{
		"*":             {Status: statusUnverified, Detail: detailMissing},
		testApplication: {Status: statusExcluded, Detail: detailExcluded},
	} {
		c := h.collector()
		c.Include = include
		require.NoError(t, c.Init(t.Context()))
		require.Empty(t, c.refresh(t.Context(), make(attempts)))
		want.Process = jvm.Process{
			ID:          h.jvm.ID,
			Application: jvm.UnnamedApplication,
		}
		want.MayBeLoaded = true
		assert.Equal(t, map[procfs.ID]targetState{h.jvm.ID: want}, c.targets)
		assert.Empty(t, c.ingress.Instances(), "only its own export can identify the application")
	}
}

func TestReusedPIDStartsAnew(t *testing.T) {
	h := newHost(t)
	h.load(h.jvm.ID)
	c := h.collector()
	tried := make(attempts)
	require.Empty(t, c.refresh(t.Context(), tried))
	require.True(t, c.ingress.Admitted(testInstance))

	h.proc.Remove(h.jvm.PID)
	next := h.jvm
	next.StartTime--
	h.proc.Add(next)
	require.Equal(t, []jvm.Process{next}, c.refresh(t.Context(), tried))
	require.Len(t, c.targets, 1)
	require.Empty(t, c.ingress.Instances())
}

func TestLoadedPIDs(t *testing.T) {
	h := newHost(t)
	unmarked := fakeproc.JVM(fakeproc.PID+1, testAccount, testApplication)
	h.proc.Add(unmarked)
	h.proc.StartAgent(unmarked.PID)
	unconfirmed := fakeproc.JVM(fakeproc.PID+2, testAccount, testApplication)
	h.proc.Add(unconfirmed)
	h.mark(unconfirmed.ID)
	exited := fakeproc.JVM(fakeproc.PID+3, testAccount, testApplication)
	h.mark(exited.ID)

	pids, err := loadedPIDs(t.Context(), h.proc.Dir, h.markers)
	require.NoError(t, err)
	require.Equal(t, []int{unmarked.PID, unconfirmed.PID}, pids)

	_, err = loadedPIDs(t.Context(), h.proc.Dir, h.proc.Dir+"/uptime")
	require.ErrorContains(t, err, "cannot read the Java load history")
	h.proc.Remove(1)
	_, err = loadedPIDs(t.Context(), h.proc.Dir, h.markers)
	require.ErrorIs(t, err, jvm.ErrHidden)
}
