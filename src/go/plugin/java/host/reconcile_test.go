// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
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
		selects func(string) bool
		change  func(*fakehost.Host)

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
			selects: nothing,
			status:  statusExcluded, detail: detailExcluded,
		},
		"excluded after a load": {
			marked: true, agent: true,
			selects: nothing,
			status:  statusExcluded, detail: detailExcluded, restart: true,
		},
		"excluded after a load and without its marker": {
			attempt: outcome(protocol.Attached),
			selects: nothing,
			status:  statusExcluded, detail: detailExcluded, restart: true,
		},
		"unsupported": {
			marked: true, agent: true,
			change: func(f *fakehost.Host) { f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(0, 0)) },
			status: statusUnsupported, detail: "Root-owned JVMs are unsupported", restart: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			if test.marked {
				f.Mark(f.JVM.ID)
			}
			if test.agent {
				f.Proc.StartAgent(f.JVM.PID)
			}
			if test.change != nil {
				test.change(f)
			}
			if test.selects == nil {
				test.selects = everything
			}
			reg := enroll(h, test.selects)
			if test.attempt.Status != "" {
				reg.tried[f.JVM.ID] = test.attempt
			}
			h.refresh(t.Context())

			require.Len(t, h.targets, 1)
			got := h.targets[f.JVM.ID]
			assert.Equal(t, targetState{
				Process:     got.Process,
				Status:      test.status,
				Detail:      test.detail,
				MayBeLoaded: test.restart,
			}, got)
			assert.Equal(t, f.JVM.ID, got.ID)
			assert.Equal(t, test.admitted, reg.ingress.Admitted(fakehost.Instance))
			if test.pending {
				assert.Equal(t, []jvm.Process{f.JVM}, reg.pending)
			} else {
				assert.Empty(t, reg.pending)
			}
		})
	}
}

func TestMissingJVMKeepsAdmissionUntilExit(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, everything)
	h.refresh(t.Context())
	require.Empty(t, reg.pending)

	// Still running, but not recognizable as a JVM.
	f.Proc.WriteOf(f.JVM.PID, "comm", "renamed\n")
	h.refresh(t.Context())
	require.Empty(t, reg.pending)
	assert.Equal(t, targetState{
		Process:     f.JVM,
		Status:      statusUnverified,
		Detail:      detailMissing,
		MayBeLoaded: true,
	}, h.targets[f.JVM.ID])
	assert.True(t, reg.ingress.Admitted(fakehost.Instance))

	// A failed list proves nothing.
	f.Proc.Remove(f.JVM.PID)
	f.Proc.Remove(1)
	h.refresh(t.Context())
	require.Empty(t, reg.pending)
	assert.True(t, reg.ingress.Admitted(fakehost.Instance))

	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	h.refresh(t.Context())
	require.Empty(t, reg.pending)
	assert.Empty(t, h.targets)
	assert.Empty(t, reg.ingress.Instances())
}

func TestFunctionRecoversFromFailedList(t *testing.T) {
	f, h := newHost(t)
	log := recordLog(h)
	for range 2 {
		f.Proc.Remove(1)
		h.refresh(t.Context())
		_, err := h.Applications()
		require.ErrorIs(t, err, jvm.ErrHidden)
		f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
		h.refresh(t.Context())
		require.Len(t, applications(t, h), 1)
	}
	require.Equal(t, 2, log.count("Java applications are not listed"), "a cause that returns is logged again")
}

func TestMarkedProcessThatWasNeverListed(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	f.Proc.WriteOf(f.JVM.PID, "comm", "renamed\n")
	for name, test := range map[string]struct {
		selects func(string) bool
		want    targetState
	}{
		"every application": {selects: everything, want: targetState{
			Status: statusUnverified,
			Detail: detailMissing,
		}},
		"no application": {selects: nothing, want: targetState{
			Status: statusExcluded,
			Detail: detailExcluded,
		}},
	} {
		reg := enroll(h, test.selects)
		clear(h.targets)
		h.refresh(t.Context())
		require.Empty(t, reg.pending)
		want := test.want
		want.Process = jvm.Process{
			ID:          f.JVM.ID,
			Application: jvm.UnnamedApplication,
		}
		want.MayBeLoaded = true
		assert.Equal(t, map[procfs.ID]targetState{f.JVM.ID: want}, h.targets, name)
		assert.Empty(t, reg.ingress.Instances(), "only its own export can identify the application")
	}
}

func TestReusedPIDStartsAnew(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, everything)
	h.refresh(t.Context())
	require.Empty(t, reg.pending)
	require.True(t, reg.ingress.Admitted(fakehost.Instance))

	f.Proc.Remove(f.JVM.PID)
	next := f.JVM
	next.StartTime--
	f.Proc.Add(next)
	h.refresh(t.Context())
	require.Equal(t, []jvm.Process{next}, reg.pending)
	require.Len(t, h.targets, 1)
	require.Empty(t, reg.ingress.Instances())
}

// The job ends after its list has read the host and before the result is used.
func TestListOfAnEndedJobChangesNothing(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, everything)
	reg.cancel = func() {}
	h.refresh(&interruptedContext{
		Context:   t.Context(),
		interrupt: sync.OnceFunc(reg.Withdraw),
	})
	require.Empty(t, h.targets)
	require.Empty(t, reg.ingress.Instances())

	h.refresh(t.Context())
	require.Equal(t, statusNotMonitored, h.targets[f.JVM.ID].Status)
}

// interruptedContext runs a function when a list checks whether it may go on.
type interruptedContext struct {
	context.Context
	interrupt func()
}

func (c *interruptedContext) Err() error {
	c.interrupt()
	return c.Context.Err()
}

func TestLoadedPIDs(t *testing.T) {
	f, _ := newHost(t)
	unmarked := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.Application)
	f.Proc.Add(unmarked)
	f.Proc.StartAgent(unmarked.PID)
	unconfirmed := fakeproc.JVM(fakeproc.PID+2, fakehost.Account, fakehost.Application)
	f.Proc.Add(unconfirmed)
	f.Mark(unconfirmed.ID)
	exited := fakeproc.JVM(fakeproc.PID+3, fakehost.Account, fakehost.Application)
	f.Mark(exited.ID)

	pids, err := loadedPIDs(t.Context(), f.Proc.Dir, f.Markers)
	require.NoError(t, err)
	require.Equal(t, []int{unmarked.PID, unconfirmed.PID}, pids)

	_, err = loadedPIDs(t.Context(), f.Proc.Dir, f.Proc.Dir+"/uptime")
	require.ErrorContains(t, err, "cannot read the Java load history")
	f.Proc.Remove(1)
	_, err = loadedPIDs(t.Context(), f.Proc.Dir, f.Markers)
	require.ErrorIs(t, err, jvm.ErrHidden)
}
