// SPDX-License-Identifier: GPL-3.0-or-later

package metrix_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func TestCheckSnapshotObservationError(t *testing.T) {
	store := metrix.NewCollectorStore()
	rows := metrix.NewRows[string](store.Write().SnapshotMeter("svc"), "peers", "value")
	initial := store.Read().CollectMeta()
	read := func(context.Context) (string, error) { return "peer", nil }
	errPartial := errors.New("incomplete listing")
	result := errPartial
	observe := func(name string) error {
		rows.Add(name, nil)
		rows.EndListing(true)
		return result
	}

	require.ErrorIs(t, metrix.CheckSnapshot(t.Context(), store, read, observe), errPartial)
	require.False(t, rows.Known("peer"))
	result = nil
	require.NoError(t, metrix.CheckSnapshot(t.Context(), store, read, observe))
	require.True(t, rows.Known("peer"))
	require.Equal(t, initial, store.Read().CollectMeta())
}

func TestCheckSnapshotReadErrorAndCancellation(t *testing.T) {
	store := metrix.NewCollectorStore()
	rows := metrix.NewRows[string](store.Write().SnapshotMeter("svc"), "peers", "value")
	initial := store.Read().CollectMeta()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	readErr := errors.New("failed to read listing")
	read := func(context.Context) (string, error) { return "peer", readErr }
	observe := func(key string) error {
		rows.Add(key, nil)
		rows.EndPoll(2)
		cancel()
		return nil
	}
	require.ErrorIs(t, metrix.CheckSnapshot(ctx, store, read, observe), readErr)
	require.NoError(t, ctx.Err(), "a failed read must skip observation")
	readErr = nil
	require.ErrorIs(t, metrix.CheckSnapshot(ctx, store, read, observe), context.Canceled)
	require.False(t, rows.Known("peer"))
	require.Equal(t, initial, store.Read().CollectMeta())
}
