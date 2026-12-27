// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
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
