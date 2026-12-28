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
		_, withdraw := register(t, h, everything)
		defer withdraw()
		synctest.Wait()
		require.Len(t, f.Attached(), 1, "a new job needs no more time")

		init := fakeproc.Stat("systemd", "S", 1)
		for minute, change := range []func(){
			func() {},
			// A failed list uses the same delay.
			func() { f.Proc.WriteOf(1, "stat", init) },
		} {
			f.Proc.Add(fakeproc.JVM(fakeproc.PID+1+minute, fakehost.Account, fakehost.Application))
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

		f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar"))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Len(t, applications(t, h), 2)
		require.Empty(t, f.Attached())
		require.Empty(t, opened)

		// A withdrawal requests a list at once.
		_, withdraw := register(t, h, nothing)
		synctest.Wait()
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+2, fakehost.Account, "billing.jar"))
		withdraw()
		synctest.Wait()
		require.Equal(
			t,
			[]string{statusNotMonitored, statusNotMonitored, statusNotMonitored},
			statuses(applications(t, h)),
		)
	})
}

func TestWithdrawWhileAttaching(t *testing.T) {
	f, h := newHost(t)
	h.sys.Interval = 20 * time.Millisecond
	started, stopped := make(chan struct{}), make(chan struct{})
	h.sys.Attach = func(ctx context.Context, _ protocol.AttachRequest) protocol.AttachResult {
		// A second JVM must appear in the list while this load is running.
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "other.jar"))
		close(started)
		<-ctx.Done()
		// The load succeeded nevertheless.
		f.Load(f.JVM.ID)
		close(stopped)
		return protocol.AttachResult{
			Status: protocol.Attached,
		}
	}
	start(t, h)
	reg, withdraw := register(t, h, everything)
	<-started
	require.Eventually(t, func() bool {
		rows := applications(t, h)
		return len(rows) == 2 && rows[0].Status == statusAttaching && rows[1].Status == statusQueued
	}, 5*time.Second, 5*time.Millisecond)
	withdraw()
	select {
	case <-stopped:
	default:
		t.Fatal("the withdrawal must wait for the helper")
	}
	require.Empty(t, reg.ingress.Instances())
	rows := applications(t, h)
	require.Len(t, rows, 2)
	assert.Equal(t, statusNotMonitored, rows[0].Status)
	assert.True(t, rows[0].Restart)
	assert.Equal(t, statusNotMonitored, rows[1].Status)

	// The next job recognizes the load and never repeats it.
	loads := 0
	h.sys.Attach = func(_ context.Context, req protocol.AttachRequest) protocol.AttachResult {
		loads++
		assert.Equal(t, fakeproc.PID+1, req.PID)
		return protocol.AttachResult{
			Status: protocol.Blocked,
		}
	}
	_, withdraw = register(t, h, everything)
	require.Eventually(t, func() bool {
		rows := applications(t, h)
		return rows[0].Status == statusWaitingForData && rows[1].Status == protocol.Blocked
	}, 5*time.Second, 5*time.Millisecond)
	withdraw()
	assert.Equal(t, 1, loads)
}

// A list that starts before a load and ends after its beginning must not queue
// the same JVM again.
func TestListDuringLoadsQueuesNoSecondLoad(t *testing.T) {
	f, h := newHost(t)
	h.sys.Interval = time.Microsecond
	for i := range maxProducers - 1 {
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, fakehost.Application))
	}
	start(t, h)
	register(t, h, everything)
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
		h.sys.Attach = func(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
			if req.Application != "slow.jar" || interrupted > 0 {
				return attach(ctx, req)
			}
			<-ctx.Done()
			interrupted++
			// A list during the cancellation must not queue the JVM again.
			h.refresh(context.Background())
			rows, _ := h.Applications()
			meanwhile = statuses(rows)
			return protocol.AttachResult{
				Status: protocol.Unknown,
			}
		}
		defer start(t, h)()
		reg, withdraw := register(t, h, everything)
		defer withdraw()
		synctest.Wait()
		require.Len(t, f.Attached(), 1)
		slow := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "slow.jar")
		f.Proc.Add(slow)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, statusAttaching, applications(t, h)[1].Status)

		time.Sleep(time.Second)
		(<-opened).close()
		synctest.Wait()
		require.Equal(t, 1, interrupted, "a load ends with the port")
		require.Equal(t, []string{statusWaitingForData, statusAttaching}, meanwhile)
		f.Proc.Add(fakeproc.JVM(fakeproc.PID+2, fakehost.Account, "late.jar"))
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
		_, withdraw := register(t, h, everything)
		first := <-opened

		inUse.Store(true)
		first.close()
		time.Sleep(5*time.Minute + time.Second)
		synctest.Wait()
		require.Empty(t, opened)
		require.Equal(t, 2, log.count("Java exports are not received"), "each cause once: %s", log)

		inUse.Store(false)
		time.Sleep(time.Minute)
		synctest.Wait()
		second := <-opened
		require.Equal(t, 1, log.count("Java exports are received again"))

		// A withdrawal does not wait for the next attempt.
		second.close()
		synctest.Wait()
		began := time.Now()
		withdraw()
		require.Zero(t, time.Since(began))
	})
}
