// SPDX-License-Identifier: GPL-3.0-or-later

package pidpublish

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/stretchr/testify/require"
)

type memoryWriter struct {
	snapshot pidshm.Snapshot
	err      error
	closed   bool
}

func (w *memoryWriter) Publish(snapshot pidshm.Snapshot) error {
	if w.err != nil {
		return w.err
	}
	snapshot.Rows = slices.Clone(snapshot.Rows)
	for i, row := range snapshot.Rows {
		if row.Cachestat != nil {
			cache := *row.Cachestat
			snapshot.Rows[i].Cachestat = &cache
		}
		if row.DCStat != nil {
			dc := *row.DCStat
			snapshot.Rows[i].DCStat = &dc
		}
	}
	w.snapshot = snapshot
	return nil
}

func (w *memoryWriter) Close() { w.closed = true }

func testService() (*Service, *[]*memoryWriter, *time.Time) {
	s := New()
	now := time.Unix(100, 0)
	var writers []*memoryWriter
	s.now = func() time.Time { return now }
	s.open = func() (pidshm.Writer, error) {
		w := &memoryWriter{}
		writers = append(writers, w)
		return w, nil
	}
	return s, &writers, &now
}

func TestContributionGenerationAndProcessShutdown(t *testing.T) {
	s, writers, _ := testService()
	first, err := s.StartCachestat(10)
	require.NoError(t, err)
	require.Empty(t, *writers)
	require.NoError(t, first.Publish(nil))

	next, err := s.StartCachestat(2)
	require.NoError(t, err)
	require.True(t, (*writers)[0].closed)
	require.NoError(t, next.Publish(nil))
	first.Close()
	require.False(t, (*writers)[1].closed)
	require.ErrorIs(t, first.Publish(nil), context.Canceled)
	next.Invalidate()
	require.True(t, (*writers)[1].closed)
	require.NoError(t, next.Publish(nil))

	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	require.NoError(t, dc.Publish(nil))
	ctx, stop := context.WithCancel(t.Context())
	stop()
	s.Run(ctx)
	next.Close()
	dc.Close()
	require.True(t, (*writers)[2].closed)
	require.ErrorIs(t, next.Publish(nil), context.Canceled)
	require.ErrorIs(t, dc.Publish(nil), context.Canceled)
	_, err = s.StartCachestat(2)
	require.ErrorIs(t, err, context.Canceled)
	_, err = s.StartDCStat(2)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, *writers, 3)
	require.Equal(t, uint32(10), (*writers)[0].snapshot.CachestatInterval)
	require.Equal(t, uint32(2), (*writers)[1].snapshot.CachestatInterval)
	require.Equal(t, uint32(2), (*writers)[2].snapshot.CachestatInterval)
	require.Equal(t, uint32(5), (*writers)[2].snapshot.DCStatInterval)
}

func TestAlternatingCadencesAndIndependentWithdrawal(t *testing.T) {
	s, writers, now := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(10)
	require.NoError(t, err)
	cached := []pidshm.CachestatRow{{PID: 1, Start: 6, CT: 1}, {PID: 4, Start: 20, CT: 1}}
	directories := []pidshm.DCStatRow{{PID: 2, Start: 10, CT: 2}, {PID: 4, Start: 20, CT: 2}}

	require.NoError(t, cache.Publish(cached))
	*now = now.Add(time.Second)
	require.NoError(t, dc.Publish(directories))
	require.Len(t, *writers, 1)
	w := (*writers)[0]
	require.Equal(t, uint32(2), w.snapshot.CachestatInterval)
	require.Equal(t, uint32(10), w.snapshot.DCStatInterval)
	require.Equal(t, []pidshm.Row{
		{Cachestat: &cached[0]},
		{DCStat: &directories[0]},
		{Cachestat: &cached[1], DCStat: &directories[1]},
	}, w.snapshot.Rows)

	// A collector can reuse its input backing array immediately after Publish.
	directories[1].CT = 100
	*now = now.Add(time.Second)
	cached[0].CT, cached[1].CT = 3, 3
	require.NoError(t, cache.Publish(cached))
	require.Equal(t, uint64(3), w.snapshot.Rows[2].Cachestat.CT)
	require.Equal(t, uint64(2), w.snapshot.Rows[2].DCStat.CT)
	cached[1].CT = 101

	dirs := []pidshm.DCStatRow{{PID: 4, Start: 20, CT: 4}}
	*now = now.Add(8 * time.Second)
	require.NoError(t, dc.Publish(dirs))
	require.Equal(t, uint64(3), w.snapshot.Rows[1].Cachestat.CT)
	require.Equal(t, uint64(4), w.snapshot.Rows[1].DCStat.CT)

	next, err := s.StartDCStat(5)
	require.NoError(t, err)
	require.ErrorIs(t, dc.Publish(nil), context.Canceled)
	dc.Close()
	require.Equal(t, uint32(0), w.snapshot.DCStatInterval)
	require.Equal(t, uint64(3), w.snapshot.Rows[1].Cachestat.CT)
	require.NoError(t, next.Publish(dirs))
	require.Equal(t, uint32(5), w.snapshot.DCStatInterval)
	require.Equal(t, uint64(3), w.snapshot.Rows[1].Cachestat.CT)
	cache.Invalidate()
	require.Equal(t, uint32(0), w.snapshot.CachestatInterval)
	require.Equal(t, []pidshm.Row{{DCStat: &dirs[0]}}, w.snapshot.Rows)
	require.NoError(t, cache.Publish(nil))
	require.Equal(t, uint32(2), w.snapshot.CachestatInterval)
	require.Equal(t, []pidshm.Row{{DCStat: &dirs[0]}}, w.snapshot.Rows)
	require.Len(t, *writers, 1)
	cache.Close()
	require.False(t, w.closed)
	next.Close()
	require.True(t, w.closed)
}

func TestFastContributorExpiresWithoutChangingSlowPeer(t *testing.T) {
	s, writers, now := testService()
	cache, err := s.StartCachestat(1)
	require.NoError(t, err)
	dc, err := s.StartDCStat(10)
	require.NoError(t, err)
	page := pidshm.CachestatRow{PID: 1, Start: 5, CT: 1}
	dir := pidshm.DCStatRow{PID: 2, Start: 6, CT: 2}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))

	w := (*writers)[0]
	*now = now.Add(7 * time.Second)
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	require.Equal(t, uint32(1), w.snapshot.CachestatInterval)
	*now = now.Add(time.Second)
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	require.Equal(t, uint32(0), w.snapshot.CachestatInterval)
	require.Equal(t, uint32(10), w.snapshot.DCStatInterval)
	require.Equal(t, []pidshm.Row{{DCStat: &dir}}, w.snapshot.Rows)

	*now = now.Add(9 * time.Second)
	page.CT = 3
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.Equal(t, uint32(10), w.snapshot.DCStatInterval)
	require.Equal(t, []pidshm.Row{{Cachestat: &page}, {DCStat: &dir}}, w.snapshot.Rows)
}

func TestPIDReuseDoesNotMergeOrResurrectOldRows(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	old := pidshm.CachestatRow{PID: 1, Start: 5, CT: 100}
	keep := pidshm.CachestatRow{PID: 7, Start: 12, CT: 100}
	reused := pidshm.DCStatRow{PID: 1, Start: 6, CT: 99}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{old, keep}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{reused}))
	w := (*writers)[0]
	require.Equal(t, []pidshm.Row{{DCStat: &reused}, {Cachestat: &keep}}, w.snapshot.Rows)
	require.NoError(t, dc.Publish(nil))
	require.Equal(t, []pidshm.Row{{Cachestat: &keep}}, w.snapshot.Rows)

	olderDir := pidshm.DCStatRow{PID: 7, Start: 11, CT: 102}
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{olderDir}))
	require.Equal(t, []pidshm.Row{{Cachestat: &keep}}, w.snapshot.Rows)
	cache.Close()
	require.Empty(t, w.snapshot.Rows)
	require.Equal(t, uint32(7), w.snapshot.DCStatInterval)
}

func TestFailedPublicationPreservesCommittedPeerAndAllowsRetry(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	page := pidshm.CachestatRow{PID: 1, Start: 5, CT: 10}
	dir := pidshm.DCStatRow{PID: 1, Start: 5, CT: 11, Current: pidshm.DCStatCounters{Reference: 4}}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	w := (*writers)[0]
	busy := errors.New("publication busy")
	w.err = busy
	pending := pidshm.DCStatRow{PID: 1, Start: 5, CT: 12, Current: pidshm.DCStatCounters{Reference: 7}}
	require.ErrorIs(t, dc.Publish([]pidshm.DCStatRow{pending}), busy)
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}}, w.snapshot.Rows)

	w.err = nil
	page.CT = 13
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}}, w.snapshot.Rows)
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{pending}))
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &pending}}, w.snapshot.Rows)
}

func TestFailedPublicationCannotRepublishOldPID(t *testing.T) {
	for _, module := range []string{"cachestat", "dcstat"} {
		t.Run(module, func(t *testing.T) {
			s, writers, _ := testService()
			cache, err := s.StartCachestat(2)
			require.NoError(t, err)
			dc, err := s.StartDCStat(7)
			require.NoError(t, err)
			page := pidshm.CachestatRow{PID: 1, Start: 5, CT: 10}
			dir := pidshm.DCStatRow{PID: 1, Start: 5, CT: 11}
			keep := pidshm.DCStatRow{PID: 2, Start: 7, CT: 11}
			require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
			require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir, keep}))
			w := (*writers)[0]
			busy := errors.New("publication busy")
			w.err = busy
			var publishNew func() error
			var publishPeer func() error
			if module == "cachestat" {
				publishNew = func() error {
					return cache.Publish([]pidshm.CachestatRow{{PID: 1, Start: 6, CT: 12}})
				}
				publishPeer = func() error { return dc.Publish([]pidshm.DCStatRow{keep}) }
			} else {
				publishNew = func() error {
					return dc.Publish([]pidshm.DCStatRow{{PID: 1, Start: 6, CT: 12}, keep})
				}
				publishPeer = func() error { return cache.Publish(nil) }
			}
			require.ErrorIs(t, publishNew(), busy)
			require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}, {DCStat: &keep}}, w.snapshot.Rows)

			w.err = nil
			require.NoError(t, publishPeer())
			require.Equal(t, []pidshm.Row{{DCStat: &keep}}, w.snapshot.Rows)
			require.NoError(t, publishNew())
			require.Len(t, w.snapshot.Rows, 2)
			if module == "cachestat" {
				require.Equal(t, uint64(6), w.snapshot.Rows[0].Cachestat.Start)
				require.Nil(t, w.snapshot.Rows[0].DCStat)
			} else {
				require.Equal(t, uint64(6), w.snapshot.Rows[0].DCStat.Start)
				require.Nil(t, w.snapshot.Rows[0].Cachestat)
			}
		})
	}
}

func TestCombinedCapacityRejectsOnlyTheCandidate(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	rows := make([]pidshm.CachestatRow, pidshm.MaxRows)
	for i := range rows {
		rows[i] = pidshm.CachestatRow{PID: uint32(i + 1), Start: 5, CT: 10}
	}
	require.NoError(t, cache.Publish(rows))
	w := (*writers)[0]
	overlapping := pidshm.DCStatRow{PID: 1, Start: 5, CT: 11}
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{overlapping}))
	require.Len(t, w.snapshot.Rows, pidshm.MaxRows)
	disjoint := pidshm.DCStatRow{PID: pidshm.MaxRows + 1, Start: 10, CT: 12}
	require.ErrorContains(t, dc.Publish([]pidshm.DCStatRow{disjoint}), "snapshot exceeds 32768 rows")
	require.Equal(t, overlapping, *w.snapshot.Rows[0].DCStat)
	rows[0].CT = 13
	require.NoError(t, cache.Publish(rows))
	require.Equal(t, []pidshm.Row{{Cachestat: &rows[0], DCStat: &overlapping}}, w.snapshot.Rows[:1])

	require.NoError(t, cache.Publish(rows[:len(rows)-1]))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{disjoint}))
	require.Len(t, w.snapshot.Rows, pidshm.MaxRows)
	require.Equal(t, disjoint, *w.snapshot.Rows[pidshm.MaxRows-1].DCStat)
}

func TestCapacityFailureCannotRepublishOldPID(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	const reused = pidshm.MaxRows + 2
	rows := make([]pidshm.CachestatRow, pidshm.MaxRows)
	for i := range rows {
		rows[i] = pidshm.CachestatRow{PID: uint32(i + 1), Start: 5, CT: 10}
	}
	rows[len(rows)-1].PID = reused
	old := pidshm.DCStatRow{PID: reused, Start: 5, CT: 11}
	require.NoError(t, cache.Publish(rows))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{old}))
	w := (*writers)[0]

	// The union exceeds capacity before the merge reaches the reused PID.
	require.ErrorContains(t, dc.Publish([]pidshm.DCStatRow{
		{PID: pidshm.MaxRows, Start: 8, CT: 12},
		{PID: reused, Start: 6, CT: 12},
	}), "snapshot exceeds 32768 rows")
	require.Equal(t, old, *w.snapshot.Rows[len(rows)-1].DCStat)
	require.NoError(t, cache.Publish(nil))
	require.Empty(t, w.snapshot.Rows)
	require.Equal(t, uint32(7), w.snapshot.DCStatInterval)
}

func TestWithdrawalFailureRestoresPeerOnNewGeneration(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	page := pidshm.CachestatRow{PID: 1, Start: 5, CT: 10}
	dir := pidshm.DCStatRow{PID: 1, Start: 5, CT: 11}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	original := (*writers)[0]
	original.err = errors.New("semaphore timeout")
	dc.Close()

	require.True(t, original.closed)
	require.Len(t, *writers, 2)
	reopened := (*writers)[1]
	require.Equal(t, pidshm.Snapshot{CachestatInterval: 2, Rows: []pidshm.Row{{Cachestat: &page}}}, reopened.snapshot)
	cache.Close()
	require.True(t, reopened.closed)
}
