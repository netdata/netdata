// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/peercred"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/netdata/netdata/go/plugins/plugin/java/javafunc"
)

func TestNextJobRepeatsOnlyRefusedLoads(t *testing.T) {
	for outcome, test := range map[string]struct {
		first  string
		second string
		loads  int
	}{
		protocol.Attached: {first: statusWaitingForData, second: statusWaitingForData, loads: 1},
		protocol.Unknown:  {first: protocol.Unknown, second: statusWaitingForData, loads: 1},
		protocol.Blocked:  {first: protocol.Blocked, second: protocol.Blocked, loads: 2},
	} {
		t.Run(outcome, func(t *testing.T) {
			f, h := newHost(t)
			f.Outcome = outcome
			start(t, h)
			_, withdraw := register(t, h, everything)
			row := waitForStatus(t, h, test.first)
			want := javafunc.Application{
				Name:       fakehost.Application,
				Service:    fakehost.Application,
				JAR:        fakehost.JAR,
				Instance:   fakehost.Instance,
				PID:        f.JVM.PID,
				Status:     test.first,
				HTTP:       "Not observed",
				Pools:      "Not observed",
				LastSample: "Never",
				Restart:    outcome != protocol.Blocked,
				Detail:     "detail of the helper",
			}
			assert.Equal(t, want, row)
			withdraw()
			want.Status, want.Detail = statusNotMonitored, detailNoJob
			assert.Equal(t, []javafunc.Application{want}, applications(t, h))

			register(t, h, everything)
			waitForStatus(t, h, test.second)
			for _, got := range f.Attached() {
				assert.Equal(t, protocol.AttachRequest{
					Version:   protocol.Version,
					PID:       f.JVM.PID,
					StartTime: f.JVM.StartTime,
					UID:       f.JVM.UID,
					GID:       f.JVM.GID,
					JAR:       fakehost.JAR,
				}, got)
			}
			assert.Len(t, f.Attached(), test.loads)
		})
	}
}

func TestFunctionExplainsJVMsWithoutJob(t *testing.T) {
	f, h := newHost(t)
	jvmOf := func(pid int) jvm.Process {
		p := fakeproc.JVM(pid, fakehost.Account, fakehost.JAR)
		f.Proc.Add(p)
		return p
	}
	f.Load(jvmOf(fakeproc.PID + 1).ID)
	f.Mark(jvmOf(fakeproc.PID + 2).ID)
	f.Proc.StartAgent(jvmOf(fakeproc.PID + 3).PID)
	f.Load(jvmOf(fakeproc.PID + 4).ID)
	f.Proc.WriteOf(fakeproc.PID+4, "status", fakeproc.Status(0, 0))
	f.Load(jvmOf(fakeproc.PID + 5).ID)
	f.Proc.WriteOf(fakeproc.PID+5, "comm", "renamed\n")
	start(t, h)
	require.Eventually(t, func() bool { return len(applications(t, h)) == 6 }, 5*time.Second, 5*time.Millisecond)
	const root = "Root-owned JVMs are unsupported"
	for i, want := range []javafunc.Application{
		{Name: fakehost.Application, Status: statusNotMonitored, Detail: detailNoJob},
		{Name: fakehost.Application, Status: statusNotMonitored, Detail: detailNoJob, Restart: true},
		{Name: fakehost.Application, Status: statusNotMonitored, Detail: detailNoJob, Restart: true},
		{Name: fakehost.Application, Status: statusNotMonitored, Detail: detailNoJob, Restart: true},
		{Name: fakehost.Application, Status: statusUnsupported, Detail: root, Restart: true},
		{Name: unnamedApplication, Status: statusNotMonitored, Detail: detailNoJob, Restart: true},
	} {
		got := applications(t, h)[i]
		assert.Equal(t, fakeproc.PID+i, got.PID)
		assert.Equal(
			t,
			want,
			javafunc.Application{
				Name:    got.Name,
				Status:  got.Status,
				Detail:  got.Detail,
				Restart: got.Restart,
			},
			"row %d",
			i,
		)
	}
	assert.Empty(t, f.Attached())
	assert.Equal(t, "127.0.0.1:0", f.Address(), "the receiver was never opened")
}

func TestRegistrationNeedsReceiver(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*testing.T, *fakehost.Host, *Host)
		err    string
	}{
		"port in use": {
			change: func(t *testing.T, f *fakehost.Host, _ *Host) {
				listener, err := f.Listen("tcp4", "127.0.0.1:338")
				require.NoError(t, err)
				t.Cleanup(func() { _ = listener.Close() })
			},
			err: "open the Java receiver",
		},
		"unknown connection owners": {
			change: func(_ *testing.T, _ *fakehost.Host, h *Host) {
				h.sys.NewPeerLookup = func() (peercred.Lookup, error) { return nil, errors.New("no owners") }
			},
			err: "no owners",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			test.change(t, f, h)
			start(t, h)
			reg, err := h.Register(everything)
			require.Nil(t, reg)
			require.ErrorContains(t, err, test.err)
			waitForStatus(t, h, statusNotMonitored)
			require.Empty(t, f.Attached())
		})
	}
}

func TestSecondRegistrationIsRefused(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	start(t, h)
	first, withdraw := register(t, h, everything)
	waitForStatus(t, h, statusWaitingForData)
	second, err := h.Register(nothing)
	require.Nil(t, second)
	require.ErrorContains(t, err, "another job")
	require.Equal(
		t,
		http.StatusOK,
		sendExport(t, first, fakehost.Account, fakehost.Instance, fakehost.EncodeExport(t, readExport(t))).Code,
	)
	withdraw()
	register(t, h, nothing)
	waitForStatus(t, h, statusExcluded)
}

// On a host that drops local connections, the lookup takes seconds to fail.
func TestSlowRegistrationDelaysNothingElse(t *testing.T) {
	f, h := newHost(t)
	var opened atomic.Int32
	h.sys.Listen = func(network, address string) (net.Listener, error) {
		opened.Add(1)
		return f.Listen(network, address)
	}
	asked, answer := make(chan struct{}, 2), make(chan error)
	t.Cleanup(func() { close(answer) })
	h.sys.NewPeerLookup = func() (peercred.Lookup, error) {
		asked <- struct{}{}
		if err := <-answer; err != nil {
			return nil, err
		}
		return f.NewPeerLookup()
	}
	for _, outcome := range []error{errors.New("no owners"), nil} {
		var reg *Registration
		registered := make(chan error, 1)
		go func() {
			var err error
			reg, err = h.Register(everything)
			registered <- err
		}()
		select {
		case <-asked:
		case err := <-registered:
			require.Fail(t, "refused without a lookup", "%v", err)
		}

		meanwhile := make(chan struct{})
		go func() {
			defer close(meanwhile)
			h.refresh(t.Context())
			rows, err := h.Applications()
			assert.NoError(t, err)
			assert.Equal(t, []string{statusNotMonitored}, statuses(rows))
			_, err = h.Register(everything)
			assert.ErrorContains(t, err, "another job")
		}()
		select {
		case <-meanwhile:
		case <-time.After(5 * time.Second):
			require.Fail(t, "the registration blocks lists, the Function or another job")
		}
		answer <- outcome
		require.ErrorIs(t, <-registered, outcome)
		if reg != nil {
			reg.Withdraw()
		}
	}
	require.EqualValues(t, 1, opened.Load(), "a refused job never opens the port")
}

func TestUnreadableHostLoadsNothing(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*fakehost.Host, *Host)
		reason string
	}{
		"hidden processes": {
			change: func(f *fakehost.Host, _ *Host) { f.Proc.Remove(1) },
			reason: "hidepid",
		},
		// A file, because root can read a directory with any mode.
		"unreadable load history": {
			change: func(f *fakehost.Host, h *Host) { h.sys.MarkerDir = f.Markers + "/file" },
			reason: "cannot read the Java load history",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			require.NoError(t, os.WriteFile(f.Markers+"/file", nil, 0o600))
			test.change(f, h)
			log := recordLog(h)
			start(t, h)
			for range 2 {
				_, withdraw := register(t, h, everything)
				require.Eventually(t, func() bool {
					_, err := h.Applications()
					return err != nil
				}, 5*time.Second, 5*time.Millisecond)
				_, err := h.Applications()
				require.ErrorContains(t, err, test.reason)
				withdraw()
			}
			require.Empty(t, f.Attached())
			require.Equal(t, 1, log.count("Java applications are not listed"))
		})
	}
}

// The service starts together with the jobs and ends before them.
func TestRegistrationWithoutRunningService(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	h.sys.Now = func() time.Time { return time.Unix(1791540100, 0) }
	// Both jobs get the same port here, so no connection may outlive its job.
	client := http.Client{
		Timeout: 3 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	export := func() int {
		t.Helper()
		body := fakehost.EncodeExport(t, readExport(t))
		reply, err := client.Do(fakehost.NewExportRequest(t, f.Address(), fakehost.Instance, body))
		require.NoError(t, err)
		defer reply.Body.Close()
		_, err = io.Copy(io.Discard, reply.Body)
		require.NoError(t, err)
		return reply.StatusCode
	}

	reg, withdraw := register(t, h, everything)
	require.Equal(t, http.StatusOK, export())
	apps, _ := reg.Collect()
	require.Len(t, apps, 1)
	assert.Equal(t, fakehost.Application, apps[0].Name, "the name comes from procfs")

	stop := start(t, h)
	waitForStatus(t, h, statusCollecting)
	stop()
	require.Equal(t, http.StatusOK, export())
	require.NoError(t, reg.Wait(canceled(t)), "a requested end is no failure")
	withdraw()
	waitForStatus(t, h, statusNotMonitored)

	_, withdraw = register(t, h, everything)
	require.Equal(t, http.StatusOK, export())
	withdraw()
	_, err := client.Do(fakehost.NewExportRequest(t, f.Address(), fakehost.Instance, nil))
	require.Error(t, err, "the port is closed")
	require.Empty(t, f.Attached())
}

func TestSelectionChangesAdmissionsWithoutReloading(t *testing.T) {
	f, h := newHost(t)
	start(t, h)
	body := fakehost.EncodeExport(t, readExport(t))
	export := func(reg *Registration) int {
		return sendExport(t, reg, fakehost.Account, fakehost.Instance, body).Code
	}
	first, withdraw := register(t, h, everything)
	waitForStatus(t, h, statusWaitingForData)
	require.Equal(t, http.StatusOK, export(first))
	withdraw()

	excluded, withdraw := register(t, h, nothing)
	require.Equal(t, http.StatusForbidden, export(excluded))
	require.True(t, waitForStatus(t, h, statusExcluded).Restart)
	withdraw()

	restored, _ := register(t, h, everything)
	require.Equal(t, http.StatusOK, export(restored))
	require.Len(t, f.Attached(), 1)
}

// A connection can still be served when its job has ended.
func TestLateExportsDoNotReachTheNextJob(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	h.sys.Now = func() time.Time { return time.Unix(1791540100, 0) }
	body := fakehost.EncodeExport(t, readExport(t))
	old, withdraw := register(t, h, everything)
	var next *Registration
	replace := sync.OnceFunc(func() {
		withdraw()
		next, _ = register(t, h, everything)
	})

	// The job is replaced after the JVM was recognized and before its export was read.
	req := fakehost.NewExportRequest(t, "127.0.0.1:338", fakehost.Instance, nil)
	req.Body = io.NopCloser(io.MultiReader(&countingReader{
		onRead: replace,
	}, bytes.NewReader(body)))
	require.Equal(t, http.StatusForbidden, serveExport(t, old, fakehost.Account, req).Code)
	// The job has ended before the JVM was recognized.
	require.Equal(t, http.StatusForbidden, sendExport(t, old, fakehost.Account, fakehost.Instance, body).Code)
	require.Empty(t, old.ingress.Instances())
	apps, _ := next.Collect()
	require.Empty(t, apps)
	require.Empty(t, next.ingress.Instances())
}

func TestCollectNamesEndedJVMs(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	h.sys.Now = func() time.Time { return time.Unix(1791540100, 0) }
	body := fakehost.EncodeExport(t, readExport(t))
	reg := enroll(h, everything)
	h.refresh(t.Context())
	export := func() {
		t.Helper()
		require.Equal(t, http.StatusOK, sendExport(t, reg, fakehost.Account, fakehost.Instance, body).Code)
	}
	export()
	apps, ended := reg.Collect()
	require.Len(t, apps, 1)
	require.Empty(t, ended)

	// It leaves the list for a moment and returns before the next collection.
	f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(0, 0))
	h.refresh(t.Context())
	f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(f.JVM.UID, f.JVM.GID))
	export()
	apps, ended = reg.Collect()
	require.Equal(t, []string{fakehost.Instance}, ended)
	require.Len(t, apps, 1)
	require.True(t, apps[0].PoolBoundary, "its charts start with a gap")

	_, ended = reg.Collect()
	require.Empty(t, ended)
	f.Proc.Remove(f.JVM.PID)
	h.refresh(t.Context())
	apps, ended = reg.Collect()
	require.Empty(t, apps)
	require.Equal(t, []string{fakehost.Instance}, ended)
}

func TestPanicEndsTheRegistration(t *testing.T) {
	f, h := newHost(t)
	reg, withdraw := register(t, h, everything)
	require.Panics(t, func() { h.Run(brokenContext{t.Context(), new(int)}) })
	require.ErrorIs(t, reg.Wait(t.Context()), ErrStopped)
	_, err := h.Applications()
	require.ErrorIs(t, err, ErrStopped)
	withdraw()
	_, err = h.Register(everything)
	require.ErrorIs(t, err, ErrStopped)
	require.Empty(t, f.Attached())
}

// brokenContext makes the first list panic.
type brokenContext struct {
	context.Context
	calls *int
}

func (c brokenContext) Err() error {
	if *c.calls++; *c.calls == 1 {
		panic("broken list")
	}
	return c.Context.Err()
}

// Jobs come and go while lists, loads and exports are running.
func TestConcurrentLifetimes(t *testing.T) {
	f, h := newHost(t)
	h.sys.Interval = time.Millisecond
	start(t, h)
	body := fakehost.EncodeExport(t, readExport(t))
	stop := make(chan struct{})
	var others sync.WaitGroup
	others.Go(func() {
		client := http.Client{
			Timeout: time.Second,
		}
		defer client.CloseIdleConnections()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = h.Applications()
			reply, err := client.Do(fakehost.NewExportRequest(t, f.Address(), fakehost.Instance, body))
			if err == nil {
				_ = reply.Body.Close()
			}
		}
	})
	for i := range 60 {
		selects := everything
		if i%3 == 0 {
			selects = nothing
		}
		reg, err := h.Register(selects)
		require.NoError(t, err)
		time.Sleep(time.Duration(i%5) * time.Millisecond)
		reg.Collect()
		reg.Withdraw()
		require.Empty(t, reg.ingress.Instances())
	}
	close(stop)
	others.Wait()
	require.Len(t, f.Attached(), 1, "one load for all jobs")
}
