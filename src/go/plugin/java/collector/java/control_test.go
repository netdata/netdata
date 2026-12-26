// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

type waitingHelper struct {
	*fixtureHelper
	scans   atomic.Int32
	started chan struct{}
	stopped chan struct{}
}

func (h *waitingHelper) discover(ctx context.Context) ([]protocol.Process, error) {
	if h.scans.Add(1) == 2 {
		return nil, errors.New("temporary discovery failure")
	}
	return h.fixtureHelper.discover(ctx)
}

func (h *waitingHelper) attach(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	close(h.started)
	<-ctx.Done()
	close(h.stopped)
	return protocol.AttachResult{
		Status: protocol.Unknown,
	}
}

func TestDiscoveryRunsImmediatelyThenEveryMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &waitingHelper{
			fixtureHelper: &fixtureHelper{},
		}
		c := New(RuntimeConfig{})
		c.helper = h
		c.LiveInstrumentation = true
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.control(ctx, &journal{}, nil) }()

		synctest.Wait()
		require.EqualValues(t, 1, h.scans.Load())
		// The second scan fails. A failed discovery uses the same delay.
		for scan := 2; scan <= 3; scan++ {
			time.Sleep(59 * time.Second)
			synctest.Wait()
			require.EqualValues(t, scan-1, h.scans.Load())
			time.Sleep(time.Second)
			synctest.Wait()
			require.EqualValues(t, scan, h.scans.Load())
		}
		cancel()
		require.NoError(t, <-done)
	})
}

func TestWithdrawalWhileAttaching(t *testing.T) {
	runtime, h := runtimeFixture(t)
	helper := &waitingHelper{
		fixtureHelper: h,
		started:       make(chan struct{}),
		stopped:       make(chan struct{}),
	}
	c := fixtureCollector(runtime, h)
	c.helper = helper
	c.scanInterval = 20 * time.Millisecond
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	go func() { done <- c.Run(ctx, func() {}) }()
	select {
	case <-helper.started:
	case <-ctx.Done():
		t.Fatal("helper did not start")
	}
	require.Eventually(t, func() bool { return helper.scans.Load() >= 3 }, time.Second, 10*time.Millisecond)
	before := readState(t, runtime)
	require.Equal(t, protocol.Unknown, before.Attempts[h.processes[0].Instance()].Status)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("withdrawal blocked")
	}
	require.Empty(t, c.credentials)
	require.Empty(t, applications(c))
	select {
	case <-helper.stopped:
	default:
		t.Fatal("worker survived owner")
	}
	require.Equal(t, before, readState(t, runtime))
}
