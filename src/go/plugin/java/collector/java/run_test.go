// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
)

func TestJobWithoutOptInRegistersNothing(t *testing.T) {
	// Without a host part, a registration would end the test.
	c := New(nil)
	c.isTerminal = func() bool { return false }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.NoError(t, c.Init(ctx))
	require.NoError(t, c.Check(ctx))
	require.NoError(t, c.Collect(ctx))
	var ready bool
	require.NoError(t, c.Run(ctx, func() { ready = true; cancel() }))
	require.True(t, ready)
	c.Cleanup(t.Context())
}

func TestJobStartedByAUserRegistersNothing(t *testing.T) {
	c := New(nil)
	c.LiveInstrumentation = true
	c.isTerminal = func() bool { return true }
	require.ErrorContains(t, c.Run(t.Context(), func() { t.Error("ready") }), "interactive")
}

func TestJobFailsWhenTheHostPartHasEnded(t *testing.T) {
	h := host.New(newTestSystem(fakehost.New(t)))
	c := New(h)
	c.LiveInstrumentation = true
	c.isTerminal = func() bool { return false }
	require.NoError(t, c.Init(t.Context()))
	err := c.Run(t.Context(), func() {
		ctx := &failingContext{
			Context: t.Context(),
		}
		ctx.broken.Store(true)
		require.Panics(t, func() { h.Run(ctx) })
	})
	require.ErrorIs(t, err, host.ErrStopped)

	err = c.Run(t.Context(), func() { t.Error("ready") })
	require.ErrorIs(t, err, host.ErrStopped)
	require.Equal(t, collectorapi.LifecycleErrorPermanent, collectorapi.ClassifyLifecycleError(err),
		"nothing starts the host part again")
}

func TestChartsEndWithTheJVM(t *testing.T) {
	f := fakehost.New(t)
	f.Load(f.JVM.ID)
	sys := newTestSystem(f)
	sys.Interval = 5 * time.Millisecond
	h := host.New(sys)
	c := New(h)
	c.LiveInstrumentation = true
	c.isTerminal = func() bool { return false }
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	ready := make(chan struct{})
	var running sync.WaitGroup
	running.Go(func() { h.Run(ctx) })
	running.Go(func() { assert.NoError(t, c.Run(ctx, func() { close(ready) })) })
	defer running.Wait()
	defer cancel()
	<-ready

	export := func() {
		t.Helper()
		payload := readExport(t)
		fakehost.StampExport(payload, time.Now())
		req := fakehost.NewExportRequest(t, f.Address(), testInstance, fakehost.EncodeExport(t, payload))
		reply, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, reply.Body.Close())
		require.Equal(t, http.StatusOK, reply.StatusCode)
	}
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	charted := func() bool {
		t.Helper()
		cycle := managed.CycleController()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(ctx))
		require.NoError(t, cycle.CommitCycleSuccess())
		_, ok := c.store.Read(metrix.ReadFlatten()).Value("http_requests", metrix.Labels{
			"measure_field": "requests",
			"instance":      testInstance,
			"application":   testApplication,
		})
		return ok
	}
	export()
	require.True(t, charted())
	require.True(t, charted(), "a JVM without a new export has a gap")

	// It leaves and returns between two collections.
	f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(0, 0))
	waitForStatus(t, h, "Unsupported")
	f.Proc.WriteOf(f.JVM.PID, "status", fakeproc.Status(f.JVM.UID, f.JVM.GID))
	waitForStatus(t, h, "Waiting for data")
	export()
	require.True(t, charted())
	require.True(t, charted(), "its new charts have a gap as well")

	f.Proc.Remove(f.JVM.PID)
	require.Eventually(t, func() bool { return !charted() }, 5*time.Second, 5*time.Millisecond)
}
