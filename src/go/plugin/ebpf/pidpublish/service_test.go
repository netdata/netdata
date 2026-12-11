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
		if row.FD != nil {
			fd := *row.FD
			snapshot.Rows[i].FD = &fd
		}
		if row.Socket != nil {
			socket := *row.Socket
			snapshot.Rows[i].Socket = &socket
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

func TestFDGenerationCadenceAndErrorMode(t *testing.T) {
	s, writers, now := testService()
	cache, err := s.StartCachestat(10)
	require.NoError(t, err)
	dc, err := s.StartDCStat(12)
	require.NoError(t, err)
	fd, err := s.StartFD(1, false)
	require.NoError(t, err)
	page := pidshm.CachestatRow{PID: 1, Start: 5, CT: 10}
	dir := pidshm.DCStatRow{PID: 1, Start: 5, CT: 11}
	delta := []pidshm.FDRow{{PID: 1, Start: 5, CT: 12, Open: 18, Close: 20, OpenErrors: 6}}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	require.NoError(t, fd.Publish(delta))
	w := (*writers)[0]
	require.Equal(t, uint32(1), w.snapshot.FDInterval)
	require.False(t, w.snapshot.FDReportErrors)
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir, FD: &delta[0]}}, w.snapshot.Rows)

	// A repeated peer publication must preserve the FD token, deltas and mode.
	before := delta[0]
	delta[0].Open = 0
	*now = now.Add(7 * time.Second)
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir, FD: &before}}, w.snapshot.Rows)
	*now = now.Add(time.Second)
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	require.Equal(t, uint32(0), w.snapshot.FDInterval)
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}}, w.snapshot.Rows)

	// Switching on after another false-mode sample withdraws its error deltas
	// before the new mode can become visible.
	require.NoError(t, fd.Publish(delta))
	enabled, err := s.StartFD(5, true)
	require.NoError(t, err)
	require.ErrorIs(t, fd.Publish(delta), context.Canceled)
	fd.Invalidate()
	fd.Close()
	require.Equal(t, uint32(0), w.snapshot.FDInterval)
	require.False(t, w.snapshot.FDReportErrors)
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}}, w.snapshot.Rows)
	busy := errors.New("publication busy")
	w.err = busy
	require.ErrorIs(t, enabled.Publish(delta), busy)
	w.err = nil
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.Equal(t, uint32(0), w.snapshot.FDInterval)
	require.False(t, w.snapshot.FDReportErrors)
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}}, w.snapshot.Rows)

	delta[0].CT++
	require.NoError(t, enabled.Publish(delta))
	require.Equal(t, uint32(5), w.snapshot.FDInterval)
	require.True(t, w.snapshot.FDReportErrors)
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir, FD: &delta[0]}}, w.snapshot.Rows)

	// A failed withdrawal must retire the original generation, including its
	// error flag, and restore both peers on the new writer at their own cadence.
	w.err = busy
	disabled, err := s.StartFD(3, false)
	require.NoError(t, err)
	require.True(t, w.closed)
	require.Len(t, *writers, 2)
	w = (*writers)[1]
	peers := pidshm.Snapshot{CachestatInterval: 10, DCStatInterval: 12, Rows: []pidshm.Row{{Cachestat: &page, DCStat: &dir}}}
	require.Equal(t, peers, w.snapshot)
	require.NoError(t, disabled.Publish(nil))
	require.Equal(t, uint32(3), w.snapshot.FDInterval)
	require.False(t, w.snapshot.FDReportErrors)
	require.Equal(t, peers.Rows, w.snapshot.Rows)
	disabled.Invalidate()
	require.Equal(t, peers, w.snapshot)
	require.NoError(t, disabled.Publish(delta))

	cache.Close()
	require.Equal(t, uint32(0), w.snapshot.CachestatInterval)
	require.Equal(t, []pidshm.Row{{DCStat: &dir, FD: &delta[0]}}, w.snapshot.Rows)
	dc.Close()
	require.Equal(t, uint32(0), w.snapshot.DCStatInterval)
	require.Equal(t, []pidshm.Row{{FD: &delta[0]}}, w.snapshot.Rows)
	require.False(t, w.closed)
	disabled.Close()
	require.True(t, w.closed)
}

func TestFourContributorsKeepOnlyNewestPID(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	fd, err := s.StartFD(10, true)
	require.NoError(t, err)
	socket, err := s.StartSocket(3)
	require.NoError(t, err)

	pages := []pidshm.CachestatRow{{PID: 1, Start: 6, CT: 10}, {PID: 5, Start: 8, CT: 10}, {PID: 7, Start: 9, CT: 10}}
	dirs := []pidshm.DCStatRow{{PID: 1, Start: 6, CT: 11}, {PID: 5, Start: 6, CT: 11}, {PID: 7, Start: 10, CT: 11}}
	files := []pidshm.FDRow{{PID: 1, Start: 7, CT: 12}, {PID: 5, Start: 6, CT: 12}, {PID: 7, Start: 10, CT: 12}}
	sockets := []pidshm.SocketRow{
		{PID: 1, Start: 8, CT: 13, TCPReceived: 2},
		{PID: 5, Start: 7, CT: 13, UDPSent: 3},
		{PID: 7, Start: 10, CT: 13, BytesSent: 4000},
	}
	require.NoError(t, cache.Publish(pages))
	require.NoError(t, dc.Publish(dirs))
	require.NoError(t, fd.Publish(files))
	require.NoError(t, socket.Publish(sockets))
	w := (*writers)[0]
	require.Equal(t, []pidshm.Row{
		{Socket: &sockets[0]},
		{Cachestat: &pages[1]},
		{DCStat: &dirs[2], FD: &files[2], Socket: &sockets[2]},
	}, w.snapshot.Rows)
	socket.Close()
	require.Zero(t, w.snapshot.SocketInterval)
	require.Equal(t, []pidshm.Row{{Cachestat: &pages[1]}, {DCStat: &dirs[2], FD: &files[2]}}, w.snapshot.Rows)
	fd.Close()
	require.Equal(t, []pidshm.Row{{Cachestat: &pages[1]}, {DCStat: &dirs[2]}}, w.snapshot.Rows)
}

func TestSocketCadenceAndGenerationWithdrawal(t *testing.T) {
	s, writers, now := testService()
	peer, err := s.StartFD(10, true)
	require.NoError(t, err)
	socket, err := s.StartSocket(1)
	require.NoError(t, err)
	file := pidshm.FDRow{PID: 20, Start: 6, CT: 10, Open: 1}
	rows := []pidshm.SocketRow{{PID: 20, Start: 6, CT: 11, TCPSent: 2}}
	require.NoError(t, peer.Publish([]pidshm.FDRow{file}))
	require.NoError(t, socket.Publish(rows))
	w := (*writers)[0]
	conn := rows[0]
	rows[0].TCPSent = 10
	*now = now.Add(7 * time.Second)
	require.NoError(t, peer.Publish([]pidshm.FDRow{file}))
	require.Equal(t, uint32(1), w.snapshot.SocketInterval)
	require.Equal(t, []pidshm.Row{{FD: &file, Socket: &conn}}, w.snapshot.Rows)

	*now = now.Add(time.Second)
	require.NoError(t, peer.Publish([]pidshm.FDRow{file}))
	peers := pidshm.Snapshot{FDInterval: 10, FDReportErrors: true, Rows: []pidshm.Row{{FD: &file}}}
	require.Equal(t, peers, w.snapshot)
	require.NoError(t, socket.Publish(rows))
	finishOld := socket.BeginScan()
	defer finishOld()

	next, err := s.StartSocket(5)
	require.NoError(t, err)
	require.ErrorIs(t, socket.Publish(rows), context.Canceled)
	require.Equal(t, peers, w.snapshot)
	require.NoError(t, next.Publish(nil))
	socket.Invalidate()
	socket.Close()
	require.Equal(t, uint32(5), w.snapshot.SocketInterval)
	require.Equal(t, peers.Rows, w.snapshot.Rows)
	next.Invalidate()
	require.Equal(t, peers, w.snapshot)
	require.NoError(t, next.Publish(rows))

	peer.Close()
	require.Equal(t, pidshm.Snapshot{SocketInterval: 5, Rows: []pidshm.Row{{Socket: &rows[0]}}}, w.snapshot)
	require.False(t, w.closed)
	next.Close()
	require.True(t, w.closed)
}

func TestSocketExchangesObservationsWithInFlightPeers(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	fd, err := s.StartFD(10, true)
	require.NoError(t, err)
	socket, err := s.StartSocket(3)
	require.NoError(t, err)

	finishSocket := socket.BeginScan()
	defer finishSocket()
	// Socket observed PID 21 before FD saw its newer task.
	stale := pidshm.SocketRow{PID: 21, Start: 6, CT: 10, TCPSent: 1}
	reused := pidshm.FDRow{PID: 21, Start: 7, CT: 11, Open: 2}
	require.NoError(t, fd.Publish([]pidshm.FDRow{reused}))
	fd.Invalidate()

	finishCache, finishDC, finishFD := cache.BeginScan(), dc.BeginScan(), fd.BeginScan()
	defer finishCache()
	defer finishDC()
	defer finishFD()
	// All peers had seen the old PID 20 before socket observed its new task.
	conn := pidshm.SocketRow{PID: 20, Start: 8, CT: 10, TCPConnectIPv4: 1}
	require.NoError(t, socket.Publish([]pidshm.SocketRow{conn, stale}))
	require.Len(t, *writers, 2)
	w := (*writers)[1]
	require.Equal(t, []pidshm.Row{{Socket: &conn}}, w.snapshot.Rows)

	socket.Close()
	require.True(t, w.closed)
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{{PID: 20, Start: 7, CT: 12}}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{{PID: 20, Start: 7, CT: 13}}))
	require.NoError(t, fd.Publish([]pidshm.FDRow{{PID: 20, Start: 7, CT: 14, Open: 1}}))
	require.Len(t, *writers, 3)
	w = (*writers)[2]
	require.Empty(t, w.snapshot.Rows)
	require.Zero(t, w.snapshot.SocketInterval)
}

func TestFailedFourContributorPublicationDiscardsReusedPID(t *testing.T) {
	for _, module := range []string{"cachestat", "dcstat", "fd", "socket"} {
		t.Run(module, func(t *testing.T) {
			s, writers, _ := testService()
			cache, err := s.StartCachestat(2)
			require.NoError(t, err)
			dc, err := s.StartDCStat(7)
			require.NoError(t, err)
			fd, err := s.StartFD(10, true)
			require.NoError(t, err)
			socket, err := s.StartSocket(3)
			require.NoError(t, err)
			page := pidshm.CachestatRow{PID: 2, Start: 5, CT: 10}
			dir := pidshm.DCStatRow{PID: 2, Start: 5, CT: 11}
			file := pidshm.FDRow{PID: 2, Start: 5, CT: 12}
			keep := pidshm.FDRow{PID: 3, Start: 7, CT: 12}
			conn := pidshm.SocketRow{PID: 2, Start: 5, CT: 13, TCPConnectIPv4: 1}
			require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
			require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
			require.NoError(t, fd.Publish([]pidshm.FDRow{file, keep}))
			require.NoError(t, socket.Publish([]pidshm.SocketRow{conn}))
			w := (*writers)[0]

			busy := errors.New("publication busy")
			w.err = busy
			var publishNew func() error
			var publishPeer func() error
			var combined pidshm.Row
			switch module {
			case "cachestat":
				reused := pidshm.CachestatRow{PID: 2, Start: 6, CT: 13}
				publishNew = func() error { return cache.Publish([]pidshm.CachestatRow{reused}) }
				publishPeer = func() error { return dc.Publish(nil) }
				combined.Cachestat = &reused
			case "dcstat":
				reused := pidshm.DCStatRow{PID: 2, Start: 6, CT: 13}
				publishNew = func() error { return dc.Publish([]pidshm.DCStatRow{reused}) }
				publishPeer = func() error { return cache.Publish(nil) }
				combined.DCStat = &reused
			case "fd":
				reused := pidshm.FDRow{PID: 2, Start: 6, CT: 13}
				publishNew = func() error { return fd.Publish([]pidshm.FDRow{reused, keep}) }
				publishPeer = func() error { return cache.Publish(nil) }
				combined.FD = &reused
			case "socket":
				reused := pidshm.SocketRow{PID: 2, Start: 6, CT: 14, TCPConnectIPv6: 1}
				publishNew = func() error { return socket.Publish([]pidshm.SocketRow{reused}) }
				publishPeer = func() error { return cache.Publish(nil) }
				combined.Socket = &reused
			}
			require.ErrorIs(t, publishNew(), busy)
			require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir, FD: &file, Socket: &conn}, {FD: &keep}}, w.snapshot.Rows)

			w.err = nil
			require.NoError(t, publishPeer())
			require.Equal(t, []pidshm.Row{{FD: &keep}}, w.snapshot.Rows)
			require.NoError(t, publishNew())
			require.Equal(t, []pidshm.Row{combined, {FD: &keep}}, w.snapshot.Rows)
		})
	}
}

func TestFDCapacityFailureDiscardsReusedPID(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(7)
	require.NoError(t, err)
	fd, err := s.StartFD(10, true)
	require.NoError(t, err)
	const reused = pidshm.MaxRows + 2
	pages := make([]pidshm.CachestatRow, pidshm.MaxRows-1)
	for i := range pages {
		pages[i] = pidshm.CachestatRow{PID: uint32(i + 1), Start: 5, CT: 10}
	}
	pages[len(pages)-1].PID = reused
	dirs := []pidshm.DCStatRow{{PID: pidshm.MaxRows - 1, Start: 5, CT: 11}, {PID: reused, Start: 5, CT: 11}}
	file := pidshm.FDRow{PID: reused, Start: 5, CT: 12}
	require.NoError(t, cache.Publish(pages))
	require.NoError(t, dc.Publish(dirs))
	require.NoError(t, fd.Publish([]pidshm.FDRow{file}))
	w := (*writers)[0]

	// The merge overflows before it reaches the reused PID.
	require.ErrorContains(t, fd.Publish([]pidshm.FDRow{
		{PID: pidshm.MaxRows, Start: 8, CT: 13},
		{PID: reused, Start: 6, CT: 13},
	}), "snapshot exceeds 32768 rows")
	require.Equal(t, pidshm.Row{Cachestat: &pages[len(pages)-1], DCStat: &dirs[1], FD: &file}, w.snapshot.Rows[pidshm.MaxRows-1])
	require.NoError(t, cache.Publish(nil))
	require.Equal(t, []pidshm.Row{{DCStat: &dirs[0]}}, w.snapshot.Rows)
	require.Equal(t, uint32(10), w.snapshot.FDInterval)
	require.True(t, w.snapshot.FDReportErrors)
}

func TestLateFDPublicationCannotResurrectAnObservedPID(t *testing.T) {
	for _, loss := range []string{"write failure", "idle", "withdrawal", "replacement", "expiry", "expiry with candidate"} {
		t.Run(loss, func(t *testing.T) {
			s, writers, now := testService()
			cache, err := s.StartCachestat(10)
			require.NoError(t, err)
			dc, err := s.StartDCStat(1)
			require.NoError(t, err)
			fd, err := s.StartFD(10, true)
			require.NoError(t, err)

			old := pidshm.CachestatRow{PID: 20, Start: 5, CT: 10}
			previous := pidshm.CachestatRow{PID: 22, Start: 8, CT: 10}
			newer := pidshm.DCStatRow{PID: 20, Start: 6, CT: 11}
			require.NoError(t, cache.Publish([]pidshm.CachestatRow{old, previous}))
			w := (*writers)[0]
			finishScan := fd.BeginScan()
			defer finishScan()
			// FD verified the old task but paused before publishing it.
			late := []pidshm.FDRow{
				{PID: 20, Start: 5, CT: 12, Open: 1},
				{PID: 21, Start: 7, CT: 12, Open: 2},
				{PID: 22, Start: 9, CT: 12, Open: 3},
			}
			if loss == "write failure" {
				busy := errors.New("publication busy")
				w.err = busy
				require.ErrorIs(t, dc.Publish([]pidshm.DCStatRow{newer}), busy)
				w.err = nil
			} else {
				require.NoError(t, dc.Publish([]pidshm.DCStatRow{newer}))
				switch loss {
				case "idle":
					require.NoError(t, dc.Publish(nil))
				case "withdrawal":
					dc.Close()
				case "replacement":
					_, err = s.StartDCStat(2)
					require.NoError(t, err)
				case "expiry":
					*now = now.Add(8 * time.Second)
					require.NoError(t, cache.Publish([]pidshm.CachestatRow{previous}))
				case "expiry with candidate":
					*now = now.Add(8 * time.Second)
				}
			}

			require.NoError(t, fd.Publish(late))
			require.Equal(t, []pidshm.Row{{FD: &late[1]}, {FD: &late[2]}}, w.snapshot.Rows)
		})
	}
}

func TestOverlappingScansKeepTheNewestPeerObservation(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	fd, err := s.StartFD(3, false)
	require.NoError(t, err)

	require.NoError(t, fd.Publish(nil))
	w := (*writers)[0]
	finishCache := cache.BeginScan()
	defer finishCache()
	finishFD := fd.BeginScan()
	defer finishFD()
	oldCache := pidshm.CachestatRow{PID: 20, Start: 6, CT: 12}
	oldFD := pidshm.FDRow{PID: 20, Start: 7, CT: 11}
	newDC := pidshm.DCStatRow{PID: 20, Start: 8, CT: 13}

	busy := errors.New("publication busy")
	w.err = busy
	require.ErrorIs(t, dc.Publish([]pidshm.DCStatRow{newDC}), busy)
	w.err = nil
	// This intermediate observation must not overwrite start 8 on FD's ticket.
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{oldCache}))
	require.NoError(t, fd.Publish([]pidshm.FDRow{oldFD}))
	require.Empty(t, w.snapshot.Rows)
}

func TestOverlappingScansTrackNewPeerIdentitiesOnly(t *testing.T) {
	s, writers, _ := testService()
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	fd, err := s.StartFD(3, false)
	require.NoError(t, err)
	dir := pidshm.DCStatRow{PID: 20, Start: 6, CT: 10}
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	w := (*writers)[0]

	finishScan := fd.BeginScan()
	defer finishScan()
	dir.CT = 11
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))
	require.Nil(t, fd.scan.starts)

	dir.Start, dir.CT = 8, 13
	busy := errors.New("publication busy")
	w.err = busy
	require.ErrorIs(t, dc.Publish([]pidshm.DCStatRow{dir}), busy)
	w.err = nil
	keep := pidshm.FDRow{PID: 21, Start: 9, CT: 12, Open: 1}
	require.NoError(t, fd.Publish([]pidshm.FDRow{{PID: 20, Start: 6, CT: 12, Open: 1}, keep}))
	require.Equal(t, []pidshm.Row{{FD: &keep}}, w.snapshot.Rows)
}

func TestPIDScanObservationsFollowTheContributorGeneration(t *testing.T) {
	s, writers, _ := testService()
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	old, err := s.StartFD(3, false)
	require.NoError(t, err)

	finishOld := old.BeginScan()
	first := pidshm.DCStatRow{PID: 20, Start: 6, CT: 13}
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{first}))
	require.NotEmpty(t, old.scan.starts)

	next, err := s.StartFD(3, false)
	require.NoError(t, err)
	require.Empty(t, old.scan)
	finishNext := next.BeginScan()
	finishOld()
	require.ErrorIs(t, old.Publish(nil), context.Canceled)
	second := pidshm.DCStatRow{PID: 20, Start: 9, CT: 14}
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{second}))
	require.NoError(t, dc.Publish(nil))
	require.NoError(t, next.Publish([]pidshm.FDRow{{PID: 20, Start: 7, CT: 15}}))
	require.Empty(t, (*writers)[0].snapshot.Rows)
	next.Close()
	require.Empty(t, next.scan)
	finishNext()
}

func TestNonoverlappingScansDoNotRetainPeerObservations(t *testing.T) {
	s, writers, now := testService()
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	fd, err := s.StartFD(3, false)
	require.NoError(t, err)

	for i := uint64(0); i < 6; i++ {
		finishFD := fd.BeginScan()
		require.NoError(t, fd.Publish([]pidshm.FDRow{{PID: 20, Start: 8, CT: 10 + i}}))
		require.Nil(t, fd.scan.starts)
		finishFD()
		*now = now.Add(time.Second)

		finishDC := dc.BeginScan()
		require.NoError(t, dc.Publish([]pidshm.DCStatRow{{PID: 21, Start: 9, CT: 10 + i}}))
		require.Nil(t, dc.scan.starts)
		finishDC()
		*now = now.Add(time.Second)
	}
	require.Equal(t, uint32(3), (*writers)[0].snapshot.FDInterval)
	require.Equal(t, uint32(5), (*writers)[0].snapshot.DCStatInterval)
	require.Len(t, (*writers)[0].snapshot.Rows, 2)
}

func TestOverflowingAnOutstandingScanAllowsTheNextScanToRetry(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	fd, err := s.StartFD(3, false)
	require.NoError(t, err)

	finishScan := fd.BeginScan()
	pages := make([]pidshm.CachestatRow, pidshm.MaxRows)
	for i := range pages {
		pages[i] = pidshm.CachestatRow{PID: uint32(i + 1), Start: 5, CT: 10}
	}
	require.NoError(t, cache.Publish(pages))
	require.Len(t, fd.scan.starts, pidshm.MaxRows)
	pages[0].Start = 6
	require.NoError(t, cache.Publish(pages[:1]))
	require.False(t, fd.scan.overflow)
	require.Equal(t, uint64(6), fd.scan.starts[1])

	extra := pidshm.CachestatRow{PID: pidshm.MaxRows + 1, Start: 7, CT: 11}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{extra}))
	require.True(t, fd.scan.overflow)
	require.Nil(t, fd.scan.starts)
	w := (*writers)[0]
	require.ErrorContains(t, fd.Publish([]pidshm.FDRow{{PID: 1, Start: 4, CT: 12, Open: 1}}), "scan overlapped more")
	require.Equal(t, []pidshm.Row{{Cachestat: &extra}}, w.snapshot.Rows)
	require.Zero(t, w.snapshot.FDInterval)
	finishScan()

	finishRetry := fd.BeginScan()
	defer finishRetry()
	fresh := pidshm.FDRow{PID: 2, Start: 8, CT: 13, Open: 2}
	require.NoError(t, fd.Publish([]pidshm.FDRow{fresh}))
	require.Equal(t, []pidshm.Row{{FD: &fresh}, {Cachestat: &extra}}, w.snapshot.Rows)
}

func TestCachestatIdentityWitnessRetiresOnlyOlderPeerRows(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	fd, err := s.StartFD(3, false)
	require.NoError(t, err)
	dirs := []pidshm.DCStatRow{
		{PID: 20, Start: 5, CT: 10}, {PID: 21, Start: 8, CT: 10},
		{PID: 22, Start: 10, CT: 10}, {PID: 25, Start: 11, CT: 10},
	}
	files := []pidshm.FDRow{{PID: 20, Start: 5, CT: 11}, {PID: 21, Start: 8, CT: 11}}
	require.NoError(t, dc.Publish(dirs))
	require.NoError(t, fd.Publish(files))
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{
		{PID: 20, Start: 6}, {PID: 21, Start: 8}, {PID: 22, Start: 9}, {PID: 23, Start: 11},
	}))
	w := (*writers)[0]
	want := []pidshm.Row{{DCStat: &dirs[1], FD: &files[1]}, {DCStat: &dirs[2]}, {DCStat: &dirs[3]}}
	require.Equal(t, want, w.snapshot.Rows)
	require.NoError(t, cache.Publish(nil))
	require.Equal(t, want, w.snapshot.Rows)
}

func TestFailedCachestatIdentityWitnessFencesLateFDPublication(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	fd, err := s.StartFD(3, false)
	require.NoError(t, err)
	page := pidshm.CachestatRow{PID: 20, Start: 5, CT: 10}
	dir := pidshm.DCStatRow{PID: 20, Start: 5, CT: 11}
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))
	require.NoError(t, dc.Publish([]pidshm.DCStatRow{dir}))

	finishFD := fd.BeginScan()
	defer finishFD()
	candidate := []pidshm.FDRow{{PID: 20, Start: 5, CT: 12, Open: 1}, {PID: 21, Start: 10, CT: 12, Open: 2}}
	w := (*writers)[0]
	busy := errors.New("publication busy")
	w.err = busy
	require.ErrorIs(t, cache.Publish([]pidshm.CachestatRow{{PID: 20, Start: 6}}), busy)
	w.err = nil
	require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dir}}, w.snapshot.Rows)
	require.NoError(t, fd.Publish(candidate))
	require.Equal(t, []pidshm.Row{{FD: &candidate[1]}}, w.snapshot.Rows)
}

func TestCachestatIdentityWitnessDoesNotUseSnapshotCapacity(t *testing.T) {
	s, writers, _ := testService()
	cache, err := s.StartCachestat(2)
	require.NoError(t, err)
	dc, err := s.StartDCStat(5)
	require.NoError(t, err)
	dirs := make([]pidshm.DCStatRow, pidshm.MaxRows)
	for i := range dirs {
		dirs[i] = pidshm.DCStatRow{PID: uint32(i + 1), Start: 5, CT: 10}
	}
	require.NoError(t, dc.Publish(dirs))
	require.NoError(t, cache.Publish([]pidshm.CachestatRow{{PID: pidshm.MaxRows + 1, Start: 6}}))
	w := (*writers)[0]
	require.Len(t, w.snapshot.Rows, pidshm.MaxRows)
	require.Equal(t, pidshm.Row{DCStat: &dirs[len(dirs)-1]}, w.snapshot.Rows[len(dirs)-1])
}

func TestOverflowedScanPublishesOnlyIdentityWitnesses(t *testing.T) {
	for _, withMetrics := range []bool{false, true} {
		name := "witness only"
		if withMetrics {
			name = "witness and metric"
		}
		t.Run(name, func(t *testing.T) {
			s, writers, _ := testService()
			cache, err := s.StartCachestat(2)
			require.NoError(t, err)
			dc, err := s.StartDCStat(5)
			require.NoError(t, err)
			page := pidshm.CachestatRow{PID: 1, Start: 5, CT: 10}
			require.NoError(t, cache.Publish([]pidshm.CachestatRow{page}))

			finishScan := cache.BeginScan()
			defer finishScan()
			dirs := make([]pidshm.DCStatRow, pidshm.MaxRows)
			for i := range dirs {
				dirs[i] = pidshm.DCStatRow{PID: uint32(i + 1), Start: 5, CT: 11}
			}
			require.NoError(t, dc.Publish(dirs))
			keep := pidshm.DCStatRow{PID: pidshm.MaxRows + 1, Start: 7, CT: 12}
			require.NoError(t, dc.Publish([]pidshm.DCStatRow{dirs[0], keep}))
			w := (*writers)[0]
			rows := []pidshm.CachestatRow{{PID: 1, Start: 6}}
			if withMetrics {
				rows = append(rows, pidshm.CachestatRow{PID: 2, Start: 4, CT: 13})
				require.ErrorContains(t, cache.Publish(rows), "scan overlapped more")
				require.Equal(t, []pidshm.Row{{Cachestat: &page, DCStat: &dirs[0]}, {DCStat: &keep}}, w.snapshot.Rows)
				return
			}

			require.NoError(t, cache.Publish(rows))
			require.Equal(t, pidshm.Snapshot{
				CachestatInterval: 2,
				DCStatInterval:    5,
				Rows:              []pidshm.Row{{DCStat: &keep}},
			}, w.snapshot)
		})
	}
}
