// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// bubble connects the host part to a receiver without network, so that time can
// advance. It returns every receiver that was opened.
func bubble(t *testing.T, h *Host) chan *silentListener {
	t.Helper()
	opened := make(chan *silentListener, 10)
	h.sys.Listen = func(string, string) (net.Listener, error) {
		l := &silentListener{
			closed: make(chan struct{}),
		}
		l.close = sync.OnceFunc(func() { close(l.closed) })
		opened <- l
		return l, nil
	}
	return opened
}

// silentListener waits for connections until somebody closes it.
type silentListener struct {
	closed chan struct{}
	close  func()
}

func (l *silentListener) Accept() (net.Conn, error) {
	<-l.closed
	return nil, net.ErrClosed
}

func (l *silentListener) Close() error { l.close(); return nil }

func (l *silentListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestListRunsImmediatelyThenEveryMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h := newHost(t)
		bubble(t, h)
		defer start(t, h)()
		synctest.Wait()
		_, withdraw := register(t, h, checkout, LoadRuntime)
		defer withdraw()
		synctest.Wait()
		require.Len(t, f.Attached(), 1, "a new job needs no more time")

		init := fakeproc.Stat("systemd", "S", 1)
		for minute, change := range []func(){
			func() {},
			// A failed list uses the same delay.
			func() { f.Proc.WriteOf(1, "stat", init) },
		} {
			f.Proc.Add(fakeproc.JVM(fakeproc.PID+1+minute, fakehost.Account, fakehost.JAR))
			time.Sleep(59 * time.Second)
			synctest.Wait()
			require.Len(t, f.Attached(), minute+1)
			change()
			time.Sleep(time.Second)
			synctest.Wait()
			require.Len(t, f.Attached(), minute+2)
			f.Proc.Remove(1)
		}
	})
}

func TestListContinuesWithoutJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h := newHost(t)
		opened := bubble(t, h)
		defer start(t, h)()
		synctest.Wait()
		require.Len(t, applications(t, h), 1)

		orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
		f.Proc.Add(orders)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Len(t, applications(t, h), 2)

		// A new job requests a list at once, also when it never loads the agent.
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+2, fakehost.Account, "orders.jar"))
		reg, withdraw := register(t, h, orders.Application, LoadNever)
		synctest.Wait()
		require.Equal(t, &JVMs{NotLoaded: 2}, reg.Collect().JVMs)
		withdraw()
		require.Equal(
			t,
			[]string{statusNotMonitored, statusNotMonitored, statusNotMonitored},
			statuses(applications(t, h)),
		)
		require.Empty(t, f.Attached())
		require.Empty(t, opened)
	})
}

// A job ends while the agent is being loaded for it. Another job has a JVM in the
// queue and one that already reports.
func TestWithdrawWhileAttaching(t *testing.T) {
	f, h := newHost(t)
	h.sys.Interval = 20 * time.Millisecond
	loaded := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
	f.Proc.Add(loaded)
	f.Load(loaded.ID)
	started, stopped := make(chan struct{}), make(chan struct{})
	h.sys.Attach = func(ctx context.Context, req protocol.Request) protocol.Result {
		if req.PID != f.JVM.PID {
			return f.Attach(ctx, req)
		}
		// A further JVM must appear in the list while this load is running.
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+2, fakehost.Account, "orders.jar"))
		close(started)
		<-ctx.Done()
		// The load succeeded nevertheless.
		f.Load(f.JVM.ID)
		close(stopped)
		return protocol.Result{
			Status: protocol.Attached,
		}
	}
	start(t, h)
	other, _ := register(t, h, loaded.Application, LoadRuntime)
	reg, withdraw := register(t, h, checkout, LoadRuntime)
	<-started
	waitForStatuses(t, h, statusAttaching, statusWaitingForData, statusQueued)
	withdraw()
	select {
	case <-stopped:
	default:
		t.Fatal("the withdrawal must wait for the helper")
	}
	require.Empty(t, reg.ingress.Instances())
	row := applications(t, h)[0]
	assert.Equal(t, statusNotMonitored, row.Status)
	assert.True(t, row.Restart)

	// The other job continues with its queue and keeps its admission.
	waitForStatuses(t, h, statusNotMonitored, statusWaitingForData, statusWaitingForData)
	require.Empty(t, other.Collect().Ended)

	// The next job recognizes the load and never repeats it.
	register(t, h, checkout, LoadRuntime)
	waitForStatuses(t, h, statusWaitingForData, statusWaitingForData, statusWaitingForData)
	require.Len(t, f.Attached(), 1)
}

// A job ends or changes while the agent is being loaded for another one.
func TestLoadContinuesWithoutOtherJobs(t *testing.T) {
	f, h := newHost(t)
	// Without the result of the helper, the row would show a running agent.
	f.Outcome = protocol.Unknown
	started, finish := make(chan struct{}), make(chan struct{})
	h.sys.Attach = func(ctx context.Context, req protocol.Request) protocol.Result {
		close(started)
		select {
		case <-ctx.Done():
			return protocol.Result{
				Status: protocol.Unknown,
				Detail: "interrupted",
			}
		case <-finish:
			return f.Attach(ctx, req)
		}
	}
	start(t, h)
	orders := applicationOf("orders.jar")
	_, withdraw := register(t, h, orders, LoadRuntime)
	register(t, h, checkout, LoadRuntime)
	<-started
	withdraw()
	_, withdraw = register(t, h, orders, LoadNever)
	withdraw()
	register(t, h, orders, LoadRuntime)
	require.Equal(t, []string{statusAttaching}, statuses(applications(t, h)))
	close(finish)
	row := waitForStatus(t, h, protocol.Unknown)
	require.Equal(t, "detail of the helper", row.Detail)
}

// A list that starts before a load and ends after its beginning must not queue
// the same JVM again.
func TestListDuringLoadsQueuesNoSecondLoad(t *testing.T) {
	f, h := newHost(t)
	h.sys.Interval = time.Microsecond
	for i := range maxProducers - 1 {
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, fakehost.JAR))
	}
	start(t, h)
	register(t, h, checkout, LoadRuntime)
	require.Eventually(t, func() bool { return len(f.Attached()) >= maxProducers }, 5*time.Second, time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	seen := make(map[int]bool)
	for _, req := range f.Attached() {
		assert.False(t, seen[req.PID], "JVM %d was attached to twice", req.PID)
		seen[req.PID] = true
	}
	for _, row := range applications(t, h) {
		assert.Equal(t, statusWaitingForData, row.Status, "%+v", row)
	}
}

func TestReceiverFailurePausesLoads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f, h := newHost(t)
		opened := bubble(t, h)
		attach := h.sys.Attach
		var interrupted int
		var meanwhile []string
		h.sys.Attach = func(ctx context.Context, req protocol.Request) protocol.Result {
			if req.JAR != "slow.jar" || interrupted > 0 {
				return attach(ctx, req)
			}
			<-ctx.Done()
			interrupted++
			// A list during the cancellation must not queue the JVM again.
			h.refresh(context.Background())
			rows, _ := h.Applications()
			meanwhile = statuses(rows)
			return protocol.Result{
				Status: protocol.Unknown,
			}
		}
		defer start(t, h)()
		reg, withdraw := register(t, h, checkout, LoadRuntime)
		defer withdraw()
		slow := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "slow.jar")
		_, withdraw = register(t, h, slow.Application, LoadRuntime)
		defer withdraw()
		synctest.Wait()
		require.Len(t, f.Attached(), 1)
		f.Proc.Add(slow)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, statusAttaching, applications(t, h)[1].Status)

		time.Sleep(time.Second)
		(<-opened).close()
		synctest.Wait()
		require.Equal(t, 1, interrupted, "a load ends with the port")
		require.Equal(t, []string{statusWaitingForData, statusAttaching}, meanwhile)
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+2, fakehost.Account, "slow.jar"))
		time.Sleep(59 * time.Second)
		synctest.Wait()
		require.Empty(t, opened)
		require.Len(t, f.Attached(), 1, "nothing is loaded without the port")
		require.Equal(t, []string{statusWaitingForData, statusQueued, statusQueued}, statuses(applications(t, h)))
		h.mu.Lock()
		admitted := reg.ingress.Admitted(fakehost.Instance)
		h.mu.Unlock()
		require.True(t, admitted)

		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, opened, 1)
		require.Len(t, f.Attached(), 3, "the interrupted load left no marker")
		require.NoError(t, reg.Wait(canceled(t)))
	})
}

func TestReceiverIsOpenedAgainUntilItWorks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, h := newHost(t)
		log := recordLog(h)
		opened := bubble(t, h)
		listen := h.sys.Listen
		var inUse atomic.Bool
		h.sys.Listen = func(network, address string) (net.Listener, error) {
			if inUse.Load() {
				return nil, errors.New("address already in use")
			}
			return listen(network, address)
		}
		defer start(t, h)()
		_, withdraw := register(t, h, checkout, LoadRuntime)
		orders := applicationOf("orders.jar")
		_, withdrawOther := register(t, h, orders, LoadRuntime)
		first := <-opened

		inUse.Store(true)
		first.close()
		synctest.Wait()
		// The running jobs wait for the receiver. A new one fails with the cause.
		withdrawOther()
		_, err := h.Register(orders, LoadRuntime)
		require.ErrorIs(t, err, net.ErrClosed)
		time.Sleep(5*time.Minute + time.Second)
		synctest.Wait()
		require.Empty(t, opened)
		require.Equal(t, 2, log.count("Java exports are not received"), "each cause once: %s", log)
		_, err = h.Register(orders, LoadRuntime)
		require.ErrorContains(t, err, "address already in use")
		_, withdrawOther = register(t, h, orders, LoadNever)
		withdrawOther()

		inUse.Store(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		second := <-opened
		require.Equal(t, 1, log.count("Java exports are received again"))
		_, withdrawOther = register(t, h, orders, LoadRuntime)
		withdrawOther()

		// A withdrawal does not wait for the next attempt.
		second.close()
		synctest.Wait()
		began := time.Now()
		withdraw()
		require.Zero(t, time.Since(began))
		// The next jobs do not inherit the failure.
		_, withdraw = register(t, h, checkout, LoadRuntime)
		_, withdrawOther = register(t, h, orders, LoadRuntime)
		withdrawOther()
		withdraw()
		require.Len(t, opened, 1)
	})
}
