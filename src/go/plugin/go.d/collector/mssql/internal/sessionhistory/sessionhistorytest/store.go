// SPDX-License-Identifier: GPL-3.0-or-later

// Package sessionhistorytest runs a session history for tests.
package sessionhistorytest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Run returns a store in a directory of its own that runs, as the process runs it, until the test ends.
func Run(t testing.TB) *sessionhistory.Store {
	t.Helper()
	state := t.TempDir()
	store := sessionhistory.NewStore(t.TempDir(), eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: state,
		}
	}))
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		store.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
		assert.NoError(t, store.Finalize(context.Background()))
	})
	return store
}
