// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// The limit is for the host, whatever the jobs of the loaded JVMs say now.
func TestProducerLimitCountsLivingMarkers(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, checkout, LoadRuntime)
	enroll(h, applicationOf("orders.jar"), LoadNever)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, []string{"orders.jar", "billing.jar"}[i%2])
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	h.refresh(t.Context())
	require.Nil(t, h.dispatch())
	row := applications(t, h)[0]
	assert.Equal(t, statusDeferred, row.Status)
	assert.Equal(t, detailDeferred, row.Detail)
	assert.False(t, row.Restart)
	assert.Equal(t, &JVMs{Waiting: 1}, reg.Collect().JVMs)
	assert.Empty(t, reg.tried)

	// An exit releases one place, although its marker remains until the next load.
	f.Proc.Remove(fakeproc.PID + 1)
	h.refresh(t.Context())
	assert.Equal(t, statusQueued, applications(t, h)[0].Status)
	next := h.dispatch()
	require.NotNil(t, next)
	assert.Equal(t, f.JVM, next.process)
}

// The queue was filled when there was room for one more JVM.
func TestLimitIsCheckedBeforeEveryLoad(t *testing.T) {
	f, h := newHost(t)
	enroll(h, checkout, LoadRuntime)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR))
	h.refresh(t.Context())
	require.Len(t, h.pending, 2)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+2+i, fakehost.Account, fakehost.JAR)
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	require.Nil(t, h.dispatch())
	require.Empty(t, h.pending)
	require.Equal(t, []string{statusDeferred, statusDeferred}, statuses(applications(t, h)))
}

// The user has chosen the JVMs with the launch option, so the limit is not for them.
func TestLimitDoesNotStopChecks(t *testing.T) {
	f, h := newHost(t)
	for i := range maxProducers {
		p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, "billing.jar")
		f.Mark(p.ID)
		f.Proc.Add(p)
	}
	orders := fakeproc.JVM(fakeproc.PID+100, fakehost.Account, "orders.jar")
	f.Proc.Add(orders)
	enroll(h, checkout, LoadRuntime)
	reg := enroll(h, orders.Application, LoadStartup)
	h.refresh(t.Context())
	require.Equal(t, []jvm.Process{orders}, h.pending)
	next := h.dispatch()
	require.NotNil(t, next)
	require.Equal(t, orders, next.process)
	require.False(t, next.loads())
	require.Empty(t, reg.ingress.Instances(), "a check admits no exports")
	require.Nil(t, h.dispatch())
	require.Equal(t, statusDeferred, applications(t, h)[0].Status)

	h.settle(next, f.Check(t.Context(), next.request()), false)
	h.refresh(t.Context())
	require.Empty(t, h.pending, "one check for each JVM")
	require.Equal(t, &JVMs{NotLoaded: 1}, reg.Collect().JVMs)
	require.Empty(t, reg.ingress.Instances())
}

func TestInterruptedCheckIsRepeated(t *testing.T) {
	_, h := newHost(t)
	reg := enroll(h, checkout, LoadStartup)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	row := applications(t, h)[0]
	require.Equal(t, statusChecking, row.Status)
	require.False(t, row.Restart, "a check loads nothing")
	h.refresh(t.Context())
	require.Empty(t, h.pending, "the check is still running")
	h.settle(next, protocol.Result{
		Status: protocol.Unknown,
	}, true)
	require.Empty(t, reg.tried)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
}

func TestRefusedLoadIsNotRepeated(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	require.Empty(t, h.pending)
	require.True(t, reg.ingress.Admitted(fakehost.Instance), "the agent exports before the helper answers")
	h.settle(next, protocol.Result{
		Status: protocol.Blocked,
		Detail: "refused",
	}, false)
	require.False(t, reg.ingress.Admitted(fakehost.Instance))
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	row := applications(t, h)[0]
	assert.Equal(t, protocol.Blocked, row.Status)
	assert.Equal(t, "refused", row.Detail)
	assert.False(t, row.Restart)

	// The record ends with the process, so a new one can use the same PID.
	f.Proc.Remove(f.JVM.PID)
	f.JVM.StartTime--
	f.Proc.Add(f.JVM)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
	require.Equal(t, f.JVM.ID, h.pending[0].ID)
	require.Empty(t, reg.tried)
}

func TestLoadWithoutMarkerNeedsRestart(t *testing.T) {
	_, h := newHost(t)
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)
	// Somebody removed the marker right after the load.
	h.settle(next, protocol.Result{
		Status: protocol.Attached,
	}, false)
	row := applications(t, h)[0]
	assert.Equal(t, protocol.Unknown, row.Status)
	assert.Equal(t, detailPriorLoad, row.Detail)
	assert.True(t, row.Restart)
}

// The helper was stopped, so its answer says nothing about the JVM.
func TestInterruptedLoadIsSettledByItsMarker(t *testing.T) {
	for name, test := range map[string]struct {
		loaded     bool
		unreadable bool
		status     string
		admitted   bool
		pending    int
	}{
		"before the load":   {status: statusQueued, pending: 1},
		"after the load":    {loaded: true, status: statusWaitingForData, admitted: true},
		"unreadable marker": {unreadable: true, status: protocol.Unknown, admitted: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			reg := enroll(h, checkout, LoadRuntime)
			h.refresh(t.Context())
			next := h.dispatch()
			require.NotNil(t, next)
			if test.loaded {
				f.Load(f.JVM.ID)
			}
			if test.unreadable {
				h.sys.MarkerDir = f.Proc.Dir + "/uptime"
			}
			h.settle(next, protocol.Result{
				Status: protocol.Unknown,
			}, true)
			require.Empty(t, reg.tried)
			require.Nil(t, h.current)
			require.Equal(t, []string{test.status}, statuses(applications(t, h)))
			require.Equal(t, test.admitted, reg.ingress.Admitted(fakehost.Instance))
			h.refresh(t.Context())
			require.Len(t, h.pending, test.pending)
		})
	}
}

// Jobs change between the list and the load.
func TestLoadNeedsACurrentJob(t *testing.T) {
	for name, change := range map[string]func(*Host){
		"job ended":       func(h *Host) { delete(h.registrations, checkout) },
		"job never loads": func(h *Host) { enroll(h, checkout, LoadNever) },
		"already tried": func(h *Host) {
			h.registrations[checkout].tried[h.pending[0].ID] = protocol.Result{
				Status: protocol.Blocked,
			}
		},
		"JVM gone": func(h *Host) { delete(h.targets, h.pending[0].ID) },
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
			f.Proc.Add(orders)
			before := enroll(h, checkout, LoadRuntime)
			other := enroll(h, orders.Application, LoadRuntime)
			h.refresh(t.Context())
			require.ElementsMatch(t, []jvm.Process{f.JVM, orders}, h.pending)
			h.pending = []jvm.Process{f.JVM, orders}
			change(h)
			next := h.dispatch()
			require.NotNil(t, next)
			require.Equal(t, orders, next.process)
			require.Same(t, other, next.reg)
			require.Empty(t, before.ingress.Instances())
			require.Nil(t, h.dispatch())
		})
	}
}

func TestUnreadableMarkersStopQueuedLoads(t *testing.T) {
	f, h := newHost(t)
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
	h.sys.MarkerDir = f.Proc.Dir + "/uptime"
	require.Nil(t, h.dispatch())
	require.Empty(t, h.pending)
	require.Empty(t, reg.tried)
	require.Nil(t, reg.Collect().JVMs)
	_, err := h.Applications()
	require.ErrorContains(t, err, "cannot read the Java load history")
}

// The list fails while the first of two loads is running.
func TestFailedListStopsQueuedLoads(t *testing.T) {
	f, h := newHost(t)
	f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR))
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	first := h.dispatch()
	require.NotNil(t, first)

	f.Proc.Remove(1)
	h.refresh(t.Context())
	h.settle(first, f.Attach(t.Context(), first.request()), false)
	require.Nil(t, h.dispatch())

	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	h.refresh(t.Context())
	require.ElementsMatch(t, []string{statusWaitingForData, statusQueued}, statuses(applications(t, h)))
	second := h.dispatch()
	require.NotNil(t, second)
	require.NotEqual(t, first.process.PID, second.process.PID)
}
