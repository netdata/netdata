// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestListRunsImmediatelyThenEveryMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newHost(t)
		c := h.collector()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.control(ctx, nil) }()
		synctest.Wait()
		require.Len(t, h.attached(), 1)

		init := fakeproc.Stat("systemd", "S", 1)
		for minute, change := range []func(){
			func() {},
			// A failed list uses the same delay.
			func() { h.proc.WriteOf(1, "stat", init) },
		} {
			h.proc.Add(fakeproc.JVM(fakeproc.PID+1+minute, testAccount, testApplication))
			time.Sleep(59 * time.Second)
			synctest.Wait()
			require.Len(t, h.attached(), minute+1)
			change()
			time.Sleep(time.Second)
			synctest.Wait()
			require.Len(t, h.attached(), minute+2)
			h.proc.Remove(1)
		}
		cancel()
		require.NoError(t, <-done)
	})
}

func TestStopWhileAttaching(t *testing.T) {
	h := newHost(t)
	c := h.collector()
	c.listInterval = 20 * time.Millisecond
	started, stopped := make(chan struct{}), make(chan struct{})
	c.attach = func(ctx context.Context, _ protocol.AttachRequest) protocol.AttachResult {
		// A second JVM must appear in the list while this load is running.
		h.proc.Add(fakeproc.JVM(fakeproc.PID+1, testAccount, "other.jar"))
		close(started)
		<-ctx.Done()
		close(stopped)
		return protocol.AttachResult{
			Status: protocol.Unknown,
		}
	}
	stop := h.run(c)
	<-started
	require.Eventually(t, func() bool {
		rows := applications(t, c)
		return len(rows) == 2 && rows[0].Status == statusAttaching && rows[1].Status == statusQueued
	}, 5*time.Second, 10*time.Millisecond)
	stop()
	select {
	case <-stopped:
	default:
		t.Fatal("the job must wait for the helper")
	}
	require.Empty(t, c.ingress.Instances())
	require.Empty(t, applications(t, c))
}
