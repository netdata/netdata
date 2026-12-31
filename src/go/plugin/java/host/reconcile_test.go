// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

func TestMissingJVMKeepsAdmissionUntilExit(t *testing.T) {
	f, h := newHost(t)
	now := time.Now()
	h.sys.Now = func() time.Time { return now }
	f.Load(f.JVM.ID)
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	require.Empty(t, h.pending)

	// Still running, but not recognizable as a JVM.
	f.Proc.WriteOf(f.JVM.PID, "comm", "renamed\n")
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	assert.Equal(t, &target{
		Process: f.JVM,
		marked:  true,
		missing: true,
		label:   serviceLabel(f.JVM),
		listed:  now,
	}, h.targets[f.JVM.ID])
	assert.True(t, reg.ingress.Admitted(fakehost.Instance))

	// A failed list proves nothing.
	f.Proc.Remove(1)
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	assert.True(t, reg.ingress.Admitted(fakehost.Instance))

	// Lists can fail for as long as the host runs, so exited processes must not wait for the next one.
	f.Proc.Remove(f.JVM.PID)
	h.refresh(t.Context())
	require.Error(t, h.listErr)
	assert.Empty(t, reg.ingress.Instances())

	f.Proc.WriteOf(1, "stat", fakeproc.Stat("systemd", "S", 1))
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	assert.Empty(t, h.targets)
	assert.Empty(t, reg.ingress.Instances())
}

// An export can come after the list has been read, and prove more than the list knows.
func TestRefreshKeepsJVMsAdoptedMeanwhile(t *testing.T) {
	for name, listed := range map[string]bool{"in the list": true, "started after the list": false} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			reg := enroll(h, checkout, LoadStartup)
			var targets []*target
			if listed {
				// The agent has come after the launcher gave up.
				f.Proc.StartThread(f.JVM.PID, "netdata-"+protocol.RefusedFailed)
				h.refresh(t.Context())
				require.Equal(t, []string{protocol.Blocked}, statuses(applications(t, h)))
				targets = append(targets, &target{
					Process: f.JVM,
					agent:   jvm.ReadAgent(h.sys.ProcDir, f.JVM.PID),
				})
			} else {
				f.Proc.Remove(f.JVM.PID)
				h.refresh(t.Context())
				require.Empty(t, applications(t, h))
				f.Proc.Add(f.JVM)
			}
			require.Empty(t, reg.ingress.Instances())
			f.Proc.StartAgent(f.JVM.PID)
			require.Same(t, reg, h.adopt(f.JVM.ID, fakehost.Account))
			if listed {
				require.Equal(t, []string{statusWaitingForData}, statuses(applications(t, h)), "no wait for the next list")
			}

			h.commit(targets, nil, nil)
			require.True(t, reg.ingress.Admitted(fakehost.Instance))

			// The next list knows it, or it has exited.
			f.Proc.Remove(f.JVM.PID)
			h.refresh(t.Context())
			require.Empty(t, reg.ingress.Instances())
		})
	}
}

// What was known about a process does not prove what it is now.
func TestMissingJVMIsNotAdmittedForTheNextJob(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	f.Proc.WriteOf(f.JVM.PID, "comm", "renamed\n")
	next := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	require.Empty(t, next.ingress.Instances())
	f.Proc.Add(f.JVM)
	h.refresh(t.Context())
	require.True(t, next.ingress.Admitted(fakehost.Instance))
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
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	require.Empty(t, reg.ingress.Instances(), "only its own export can identify the application")
	require.Equal(t, new(JVMs), reg.Collect().JVMs)
	require.Equal(t, []javafunc.Application{{
		Name:   unnamedApplication,
		JVM:    processLabel(jvm.Process{ID: f.JVM.ID}),
		PID:    f.JVM.PID,
		Status: statusUnverified,
		Detail: detailMissing,
	}}, applications(t, h))
	require.True(t, mayBeLoaded(t, h, applications(t, h)[0]))
}

// A JVM without a known JAR is called java, but it is not the application of java.jar.
func TestUnnamedJVMHasNoJob(t *testing.T) {
	f, h := newHost(t)
	f.Proc.Remove(f.JVM.PID)
	unnamed := fakeproc.JVM(fakeproc.PID, fakehost.Account, "java.jar")
	reg := enroll(h, unnamed.Application, LoadRuntime)
	f.Proc.Add(unnamed)
	f.Proc.WriteOf(unnamed.PID, "cmdline", "java\x00-cp\x00/x\x00Main\x00")
	f.Load(unnamed.ID)
	h.refresh(t.Context())
	row := applications(t, h)[0]
	require.Equal(t, unnamedApplication, row.Name)
	require.Equal(t, statusUnsupported, row.Status)
	require.Equal(t, new(JVMs), reg.Collect().JVMs)
	require.Empty(t, reg.ingress.Instances())
}

// A process keeps its PID and start time when it executes another program.
func TestJVMThatChangesItsApplication(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, checkout, LoadRuntime)
	orders := fakeproc.JVM(f.JVM.PID, fakehost.Account, "orders.jar")
	next := enroll(h, orders.Application, LoadRuntime)
	h.refresh(t.Context())
	require.Equal(t, []string{fakehost.Instance}, reg.ingress.Instances())
	require.Empty(t, next.ingress.Instances())

	f.Proc.Add(orders)
	h.refresh(t.Context())
	require.Empty(t, reg.ingress.Instances())
	require.Equal(t, []string{fakehost.Instance}, reg.Collect().Ended)
	require.Equal(t, []string{fakehost.Instance}, next.ingress.Instances())
}

func TestReusedPIDStartsAnew(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	require.Empty(t, h.pending)
	require.True(t, reg.ingress.Admitted(fakehost.Instance))

	f.Proc.Remove(f.JVM.PID)
	next := f.JVM
	next.StartTime--
	f.Proc.Add(next)
	h.refresh(t.Context())
	require.Len(t, h.pending, 1)
	require.Equal(t, next.ID, h.pending[0].ID)
	require.Len(t, h.targets, 1)
	require.Empty(t, reg.ingress.Instances())
}

// Jobs come and go after a list has read the host and before its result is used.
func TestListDuringAChangeOfJobs(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
	f.Proc.Add(orders)
	old, withdraw := register(t, h, checkout, LoadNever)
	var next *Registration
	h.refresh(&interruptedContext{
		Context: t.Context(),
		interrupt: sync.OnceFunc(func() {
			withdraw()
			next = enroll(h, orders.Application, LoadRuntime)
		}),
	})
	require.Equal(t, []jvm.Process{orders}, h.pending)
	require.Equal(t, &JVMs{Waiting: 1}, next.Collect().JVMs)
	require.Empty(t, old.ingress.Instances())
	rows := applications(t, h)
	require.Equal(t, []string{statusNotMonitored, statusQueued}, statuses(rows))
	require.Contains(t, rows[0].Detail, "no job for checkout@checkout")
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

func TestLoadedJVMs(t *testing.T) {
	f, _ := newHost(t)
	unmarked := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
	f.Proc.Add(unmarked)
	f.Proc.StartAgent(unmarked.PID)
	unconfirmed := fakeproc.JVM(fakeproc.PID+2, fakehost.Account, fakehost.JAR)
	f.Proc.Add(unconfirmed)
	f.Mark(unconfirmed.ID)
	exited := fakeproc.JVM(fakeproc.PID+3, fakehost.Account, fakehost.JAR)
	f.Mark(exited.ID)

	unrecognized := fakeproc.JVM(fakeproc.PID+4, fakehost.Account, fakehost.JAR)
	f.Proc.Add(unrecognized)
	f.Mark(unrecognized.ID)
	f.Proc.WriteOf(unrecognized.PID, "comm", "renamed\n")
	outside := fakeproc.JVM(fakeproc.PID+5, fakehost.Account, "orders.jar")
	f.Proc.AddAccount(fakehost.Account, "shop")
	f.Proc.Add(outside)
	f.Proc.WriteOf(outside.PID, "cgroup", "0::/user.slice/user-1.slice/session-1.scope\n")
	f.Load(outside.ID)

	loaded, err := loadedJVMs(t.Context(), f.Proc.Dir, f.Markers)
	require.NoError(t, err)
	require.Equal(t, []LoadedJVM{
		{PID: unmarked.PID, Application: "checkout", Owner: "checkout.service"},
		{PID: unconfirmed.PID, Application: "checkout", Owner: "checkout.service"},
		{PID: unrecognized.PID, Application: "java"},
		{PID: outside.PID, Application: "orders", Owner: "shop"},
	}, loaded)

	_, err = loadedJVMs(t.Context(), f.Proc.Dir, f.Proc.Dir+"/uptime")
	require.ErrorContains(t, err, "cannot read the Java load history")
	f.Proc.Remove(1)
	_, err = loadedJVMs(t.Context(), f.Proc.Dir, f.Markers)
	require.ErrorIs(t, err, jvm.ErrHidden)
}

func TestDiscoveryLearnsWhoHasTheAgent(t *testing.T) {
	f, h := newHost(t)
	second := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
	f.Proc.Add(second)
	f.Mark(second.ID) // The load never finished.
	f.Proc.StartAgent(f.JVM.PID)
	h.refresh(t.Context())
	require.Equal(t, map[procfs.ID]bool{f.JVM.ID: true}, h.discovery.(*discoveryRecorder).withAgent)
}

func TestOnlyCompleteListsAreOffered(t *testing.T) {
	f, h := newHost(t)
	offered := h.discovery.(*discoveryRecorder)
	fails := func(ctx context.Context) error { _, err := h.List(ctx); return err }
	listed, err := h.List(t.Context())
	require.NoError(t, err)
	require.Equal(t, []jvm.Process{f.JVM}, listed)
	require.Empty(t, offered.lists, "it changes nothing")
	require.ErrorIs(t, h.listErr, errNotListed)

	h.refresh(t.Context())
	require.Equal(t, [][]jvm.Process{{f.JVM}}, offered.lists)
	require.Empty(t, offered.withAgent)

	h.refresh(canceled(t))
	require.ErrorIs(t, fails(canceled(t)), context.Canceled)
	markers := h.sys.MarkerDir
	h.sys.MarkerDir = f.Proc.Dir + "/uptime"
	h.refresh(t.Context())
	require.Error(t, fails(t.Context()), "without the markers, the list of the host part fails, too")
	h.sys.MarkerDir = markers
	f.Proc.Remove(1)
	h.refresh(t.Context())
	require.ErrorIs(t, fails(t.Context()), jvm.ErrHidden)
	require.Len(t, offered.lists, 1)

	close(h.stopped)
	require.ErrorIs(t, fails(t.Context()), ErrStopped)
}
