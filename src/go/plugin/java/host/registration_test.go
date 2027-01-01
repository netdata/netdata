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
	"runtime"
	"strings"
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
		detail string
		second string
		loads  int
	}{
		protocol.Attached: {
			first:  statusWaitingForData,
			detail: detailNoData,
			second: statusWaitingForData,
			loads:  1,
		},
		protocol.Unknown: {
			first:  protocol.Unknown,
			detail: "detail of the helper",
			second: protocol.Unknown,
			loads:  1,
		},
		protocol.Blocked: {
			first:  protocol.Blocked,
			detail: "detail of the helper",
			second: protocol.Blocked,
			loads:  2,
		},
	} {
		t.Run(outcome, func(t *testing.T) {
			f, h := newHost(t)
			f.Outcome = outcome
			start(t, h)
			_, withdraw := register(t, h, checkout, LoadRuntime)
			row := waitForStatus(t, h, test.first)
			want := javafunc.Application{
				Name:   fakehost.Application,
				Owner:  "checkout.service",
				JAR:    fakehost.JAR,
				JVM:    serviceLabel(f.JVM),
				PID:    f.JVM.PID,
				Status: test.first,
				HTTP:   row.HTTP,
				Pools:  row.Pools,
				Detail: test.detail,
			}
			assert.Equal(t, want, row)
			assert.Equal(t, outcome != protocol.Blocked, mayBeLoaded(t, h, row))
			withdraw()
			want.Status, want.Detail = statusNotMonitored, `no job for checkout@checkout, held by ""`
			want.HTTP, want.Pools = "", ""
			assert.Equal(t, []javafunc.Application{want}, applications(t, h))

			register(t, h, checkout, LoadRuntime)
			waitForStatus(t, h, test.second)
			for _, got := range f.Attached() {
				assert.Equal(t, protocol.Request{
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

// The helper checks each JVM once for each job and never loads anything into it.
func TestStartupChecksEveryJVM(t *testing.T) {
	f, h := newHost(t)
	start(t, h)
	second := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
	_, withdraw := register(t, h, checkout, LoadStartup)
	require.Contains(t, waitForStatus(t, h, statusNoOption).Detail, "systemctl restart checkout.service")
	f.Proc.Add(second)
	h.refresh(t.Context())
	// The answer for the second JVM decides about the first one, too.
	waitForStatuses(t, h, statusNoOption, statusNoOption)
	withdraw()

	f.CheckOutcome = protocol.Blocked
	register(t, h, checkout, LoadStartup)
	require.Equal(t, "detail of the helper", waitForStatuses(t, h, protocol.Blocked, protocol.Blocked)[0].Detail)

	var checked []protocol.Request
	for _, p := range []jvm.Process{f.JVM, second, f.JVM, second} {
		checked = append(checked, (&task{process: p}).request())
	}
	require.ElementsMatch(t, checked, f.Checked())
	require.Empty(t, f.Attached())
}

// A JVM of each kind meets every change of the job.
func TestLoadChangesForEveryKindOfJVM(t *testing.T) {
	const loadedByHelper, withOption, refused, without = 0, 1, 2, 3
	jobs := map[Load][]string{
		LoadNever: {statusNotMonitored, statusNotMonitored, statusNotMonitored, statusNotMonitored},
		// The first JVM could have the launch option, too, so it does not stand against it.
		LoadStartup: {statusWaitingForData, statusWaitingForData, protocol.Blocked, statusNoOption},
		// The load of the helper is refused, so that this JVM stays without the agent.
		LoadRuntime: {statusWaitingForData, statusWaitingForData, protocol.Blocked, protocol.Blocked},
	}
	for from := range jobs {
		for to, want := range jobs {
			t.Run(string(from)+" to "+string(to), func(t *testing.T) {
				f, h := newHost(t)
				f.Outcome = protocol.Blocked
				for i := range 3 {
					f.Proc.Add(fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, fakehost.JAR))
				}
				f.Load(f.JVM.ID)
				f.Proc.StartAgent(fakeproc.PID + withOption)
				f.Proc.StartThread(fakeproc.PID+refused, "netdata-otel")
				start(t, h)
				_, withdraw := register(t, h, checkout, from)
				waitForStatuses(t, h, jobs[from]...)
				withdraw()
				reg, _ := register(t, h, checkout, to)
				rows := waitForStatuses(t, h, want...)

				instances := []string{
					fakeproc.JVM(rows[loadedByHelper].PID, fakehost.Account, fakehost.JAR).ID.String(),
					fakeproc.JVM(rows[withOption].PID, fakehost.Account, fakehost.JAR).ID.String(),
				}
				if to == LoadNever {
					instances = nil
				}
				h.mu.Lock()
				assert.ElementsMatch(t, instances, reg.ingress.Instances())
				h.mu.Unlock()
				for i, row := range rows {
					assert.Equal(t, i == loadedByHelper || i == withOption, mayBeLoaded(t, h, row), i)
				}
				// Only the JVM without the agent gets a load. The launch option concerns every
				// JVM that has started without it.
				for _, req := range f.Attached() {
					assert.Equal(t, fakeproc.PID+without, req.PID)
				}
				for _, req := range f.Checked() {
					assert.Contains(t, []int{fakeproc.PID + loadedByHelper, fakeproc.PID + without}, req.PID)
				}
			})
		}
	}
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
			reg, err := h.Register(checkout, LoadRuntime)
			require.Nil(t, reg)
			require.ErrorContains(t, err, test.err)
			waitForStatus(t, h, statusNotMonitored)

			register(t, h, checkout, LoadNever)
			waitForStatus(t, h, statusNotMonitored)
			require.Empty(t, f.Attached())
		})
	}
}

func TestSecondRegistrationIsRefused(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	start(t, h)
	first, withdraw := register(t, h, checkout, LoadRuntime)
	waitForStatus(t, h, statusWaitingForData)
	for _, load := range []Load{LoadRuntime, LoadNever} {
		second, err := h.Register(checkout, load)
		require.Nil(t, second)
		require.ErrorContains(t, err, "another job already monitors checkout@checkout")
	}
	require.Equal(
		t,
		http.StatusOK,
		sendExport(t, h, fakehost.Account, fakehost.Instance, fakehost.EncodeExport(t, readExport(t))).Code,
	)
	require.Empty(t, first.Collect().Ended)
	withdraw()
	listener, err := f.Listen("tcp4", "127.0.0.1:338")
	require.NoError(t, err, "a refused registration does not keep the port open")
	require.NoError(t, listener.Close())
}

// On a host that drops local connections, the lookup takes seconds to fail.
func TestSlowReceiverDelaysOnlyJobsThatNeedIt(t *testing.T) {
	f, h := newHost(t)
	var opened atomic.Int32
	h.sys.Listen = func(network, address string) (net.Listener, error) {
		opened.Add(1)
		return f.Listen(network, address)
	}
	asked, answer := make(chan struct{}, 10), make(chan error)
	t.Cleanup(func() { close(answer) })
	h.sys.NewPeerLookup = func() (peercred.Lookup, error) {
		asked <- struct{}{}
		if err := <-answer; err != nil {
			return nil, err
		}
		return f.NewPeerLookup()
	}
	noOwners := errors.New("no owners")
	for _, outcome := range []error{noOwners, noOwners, nil} {
		type result struct {
			reg *Registration
			err error
		}
		results := make(chan result, 3)
		join := func(jar string) {
			go func() {
				reg, err := h.Register(applicationOf(jar), LoadRuntime)
				results <- result{
					reg: reg,
					err: err,
				}
			}()
		}
		join("first.jar")
		select {
		case <-asked:
		case <-results:
			require.Fail(t, "a later job must try again")
		}

		meanwhile := make(chan struct{})
		go func() {
			defer close(meanwhile)
			h.refresh(t.Context())
			rows, err := h.Applications()
			assert.NoError(t, err)
			assert.Equal(t, []string{statusNotMonitored}, statuses(rows))
			reg, err := h.Register(checkout, LoadNever)
			if assert.NoError(t, err) {
				assert.Nil(t, reg.Collect().JVMs)
				reg.Withdraw()
			}
		}()
		select {
		case <-meanwhile:
		case <-time.After(5 * time.Second):
			require.Fail(t, "opening the receiver blocks lists, the Function or a job that never loads")
		}
		join("second.jar")
		join("third.jar")
		// Both must be waiting for the first one.
		require.Eventually(t, func() bool { return waitingForReceiver() == 2 }, 5*time.Second, time.Millisecond)
		answer <- outcome
		var regs []*Registration
		for range 3 {
			select {
			case got := <-results:
				require.ErrorIs(t, got.err, outcome)
				if got.reg != nil {
					regs = append(regs, got.reg)
				}
			case <-asked:
				require.Fail(t, "jobs that start together must share one attempt")
			}
		}
		for _, reg := range regs {
			reg.Withdraw()
		}
	}
	require.EqualValues(t, 1, opened.Load(), "a refused job never opens the port")
}

// waitingForReceiver counts the goroutines that wait for another job's attempt.
func waitingForReceiver() int {
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	count := 0
	for _, stack := range strings.Split(string(stacks), "\n\n") {
		if strings.Contains(stack, "sync.(*Mutex).Lock") && strings.Contains(stack, "joinReceiver") {
			count++
		}
	}
	return count
}

// The port stays open until no job needs it.
func TestReceiverLastsAsLongAsAnyJobLoads(t *testing.T) {
	f, h := newHost(t)
	var opened atomic.Int32
	h.sys.Listen = func(network, address string) (net.Listener, error) {
		opened.Add(1)
		return f.Listen(network, address)
	}
	free := func() bool {
		listener, err := net.Listen("tcp4", f.Address())
		if err == nil {
			_ = listener.Close()
		}
		return err == nil
	}
	_, withdrawNever := register(t, h, applicationOf("never.jar"), LoadNever)
	require.Equal(t, "127.0.0.1:0", f.Address())
	_, withdrawFirst := register(t, h, checkout, LoadRuntime)
	_, withdrawSecond := register(t, h, applicationOf("orders.jar"), LoadRuntime)
	require.False(t, free())
	withdrawFirst()
	require.False(t, free())
	withdrawNever()
	require.False(t, free())
	withdrawSecond()
	require.True(t, free())
	require.EqualValues(t, 1, opened.Load())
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
				reg, withdraw := register(t, h, checkout, LoadRuntime)
				require.Eventually(t, func() bool {
					_, err := h.Applications()
					return err != nil && !errors.Is(err, errNotListed)
				}, 5*time.Second, 5*time.Millisecond)
				_, err := h.Applications()
				require.ErrorContains(t, err, test.reason)
				require.Nil(t, reg.Collect().JVMs)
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
	h.sys.Now = func() time.Time { return exportTime }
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

	reg, withdraw := register(t, h, checkout, LoadRuntime)
	require.Equal(t, http.StatusOK, export())
	assert.Equal(t, Sample{}, reg.Collect(), "without a list, nobody knows the charts of a JVM")

	stop := start(t, h)
	waitForStatus(t, h, statusCollecting)
	stop()
	sample := reg.Collect()
	require.Len(t, sample.Exports, 1)
	assert.Equal(t, fakehost.Application, sample.Exports[0].Name, "the name comes from procfs")
	require.Equal(t, http.StatusOK, export())
	require.NoError(t, reg.Wait(canceled(t)), "a requested end is no failure")
	withdraw()
	waitForStatus(t, h, statusNotMonitored)

	_, withdraw = register(t, h, checkout, LoadRuntime)
	require.Equal(t, http.StatusOK, export())
	withdraw()
	_, err := client.Do(fakehost.NewExportRequest(t, f.Address(), fakehost.Instance, nil))
	require.Error(t, err, "the port is closed")
	require.Empty(t, f.Attached())
}

func TestJobChangesAdmissionsWithoutReloading(t *testing.T) {
	f, h := newHost(t)
	start(t, h)
	body := fakehost.EncodeExport(t, readExport(t))
	export := func() int { return sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code }
	_, withdraw := register(t, h, checkout, LoadRuntime)
	waitForStatus(t, h, statusWaitingForData)
	require.Equal(t, http.StatusOK, export())
	withdraw()
	require.Equal(t, http.StatusForbidden, export())

	never, withdraw := register(t, h, checkout, LoadNever)
	require.Equal(t, http.StatusForbidden, export())
	h.refresh(t.Context())
	require.Equal(t, http.StatusForbidden, export())
	require.True(t, mayBeLoaded(t, h, waitForStatus(t, h, statusNotMonitored)))
	require.Empty(t, never.Collect().Exports)
	withdraw()

	register(t, h, checkout, LoadRuntime)
	require.Equal(t, http.StatusOK, export())
	require.Len(t, f.Attached(), 1)
}

// An export can still be read when its job has ended.
func TestLateExportsDoNotReachTheNextJob(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	h.sys.Now = func() time.Time { return exportTime }
	old, withdraw := register(t, h, checkout, LoadRuntime)
	var next *Registration
	// The job is replaced after the JVM was recognized and before its export was read.
	replace := sync.OnceFunc(func() {
		withdraw()
		next, _ = register(t, h, checkout, LoadRuntime)
		h.refresh(t.Context())
	})
	req := fakehost.NewExportRequest(t, "127.0.0.1:338", fakehost.Instance, nil)
	req.Body = io.NopCloser(io.MultiReader(&countingReader{
		onRead: replace,
	}, bytes.NewReader(fakehost.EncodeExport(t, readExport(t)))))
	require.Equal(t, http.StatusForbidden, serveExport(t, h, fakehost.Account, req).Code)
	require.Empty(t, old.ingress.Instances())
	require.Equal(t, []string{fakehost.Instance}, next.ingress.Instances())
	require.Empty(t, next.Collect().Exports)
}

func TestCollectNamesEndedJVMs(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	h.sys.Now = func() time.Time { return exportTime }
	body := fakehost.EncodeExport(t, readExport(t))
	reg := enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	export := func() {
		t.Helper()
		require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
	}
	export()
	sample := reg.Collect()
	require.Len(t, sample.Exports, 1)
	require.Empty(t, sample.Ended)

	// It leaves the list for a moment and returns before the next collection.
	f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(0, 0))
	h.refresh(t.Context())
	f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(f.JVM.UID, f.JVM.GID))
	export()
	sample = reg.Collect()
	require.Equal(t, []string{fakehost.Instance}, sample.Ended)
	require.Len(t, sample.Exports, 1)
	require.True(t, sample.Exports[0].HTTPBoundary, "its charts start with a gap")

	require.Empty(t, reg.Collect().Ended)
	f.Proc.Remove(f.JVM.PID)
	h.refresh(t.Context())
	sample = reg.Collect()
	require.Empty(t, sample.Exports)
	require.Equal(t, []string{fakehost.Instance}, sample.Ended)
}

func TestPanicEndsTheRegistration(t *testing.T) {
	f, h := newHost(t)
	reg, withdraw := register(t, h, checkout, LoadRuntime)
	never, _ := register(t, h, applicationOf("orders.jar"), LoadNever)
	require.Panics(t, func() { h.Run(brokenContext{t.Context(), new(int)}) })
	require.ErrorIs(t, reg.Wait(t.Context()), ErrStopped)
	require.ErrorIs(t, never.Wait(t.Context()), ErrStopped)
	_, err := h.Applications()
	require.ErrorIs(t, err, ErrStopped)
	withdraw()
	for _, load := range []Load{LoadRuntime, LoadNever} {
		_, err = h.Register(checkout, load)
		require.ErrorIs(t, err, ErrStopped)
	}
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
	orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
	f.Proc.Add(orders)
	start(t, h)
	keepListing(t, h)
	body := fakehost.EncodeExport(t, readExport(t))
	stop := make(chan struct{})
	var others sync.WaitGroup
	for _, instance := range []string{fakehost.Instance, orders.ID.String()} {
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
				reply, err := client.Do(fakehost.NewExportRequest(t, f.Address(), instance, body))
				if err == nil {
					_ = reply.Body.Close()
				}
			}
		})
	}
	var jobs sync.WaitGroup
	for n, app := range []jvm.Application{checkout, orders.Application} {
		jobs.Go(func() {
			for i := range 60 {
				load := LoadRuntime
				if (i+n)%3 == 0 {
					load = LoadNever
				}
				reg, err := h.Register(app, load)
				if !assert.NoError(t, err) {
					return
				}
				time.Sleep(time.Duration((i+n)%5) * time.Millisecond)
				reg.Collect()
				reg.Withdraw()
				assert.Empty(t, reg.ingress.Instances())
			}
		})
	}
	jobs.Wait()
	close(stop)
	others.Wait()
	require.Len(t, f.Attached(), 2, "one load per JVM for all jobs")
	require.Empty(t, h.registrations)
	require.Nil(t, h.receiver)
}
