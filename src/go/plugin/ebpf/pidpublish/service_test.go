// SPDX-License-Identifier: GPL-3.0-or-later

package pidpublish

import (
	"context"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/stretchr/testify/require"
)

type memoryWriter struct {
	published int
	closed    bool
}

func (w *memoryWriter) Publish(rows []pidshm.CachestatRow) error { w.published++; return nil }
func (w *memoryWriter) Close()                                   { w.closed = true }

func TestContributionGenerationAndProcessShutdown(t *testing.T) {
	s := New()
	var writers []*memoryWriter
	var intervals []int
	s.open = func(interval int) (pidshm.Writer, error) {
		w := &memoryWriter{}
		writers = append(writers, w)
		intervals = append(intervals, interval)
		return w, nil
	}

	first, err := s.StartCachestat(10)
	require.NoError(t, err)
	require.Empty(t, writers)
	require.NoError(t, first.Publish(nil))

	next, err := s.StartCachestat(2)
	require.NoError(t, err)
	require.True(t, writers[0].closed)
	require.NoError(t, next.Publish(nil))
	first.Close()
	require.False(t, writers[1].closed)
	require.ErrorIs(t, first.Publish(nil), context.Canceled)
	next.Invalidate()
	require.True(t, writers[1].closed)
	require.NoError(t, next.Publish(nil))

	ctx, stop := context.WithCancel(t.Context())
	stop()
	s.Run(ctx)
	next.Close()
	require.True(t, writers[2].closed)
	require.ErrorIs(t, next.Publish(nil), context.Canceled)
	_, err = s.StartCachestat(2)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []int{10, 2, 2}, intervals)
}
