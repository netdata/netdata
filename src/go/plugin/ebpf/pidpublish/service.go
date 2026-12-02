// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidpublish owns the development plugin's v6 PID publisher.
package pidpublish

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
)

// Service owns the single v6 segment across collector job replacements.
type Service struct {
	mu     sync.Mutex
	open   func() (pidshm.Writer, error)
	now    func() time.Time
	writer pidshm.Writer
	rows   []pidshm.Row

	cachestat     *Cachestat
	dcstat        *DCStat
	cachestatData sample[pidshm.CachestatRow]
	dcstatData    sample[pidshm.DCStatRow]
	stopped       bool
}

func New() *Service {
	return &Service{open: pidshm.Open, now: time.Now}
}

func (s *Service) Run(ctx context.Context) {
	<-ctx.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.cachestat = nil
	s.dcstat = nil
	s.withdraw(sample[pidshm.CachestatRow]{}, sample[pidshm.DCStatRow]{})
}

func (s *Service) closeWriter() {
	if s.writer != nil {
		s.writer.Close()
		s.writer = nil
	}
	s.rows = nil
}

type sample[T any] struct {
	rows        []T
	interval    uint32
	publishedAt time.Time
}

func (s sample[T]) fresh(now time.Time) sample[T] {
	// Match the Agent readers' stale window independently for each contributor.
	if now.Sub(s.publishedAt) > (2*time.Duration(s.interval)+5)*time.Second {
		return sample[T]{}
	}
	return s
}

// publish commits the candidate samples and only then retains their rows.
// Both inputs must be ordered by ascending PID.
func (s *Service) publish(cache sample[pidshm.CachestatRow], dc sample[pidshm.DCStatRow]) error {
	defer func() {
		clear(s.rows)
		s.rows = s.rows[:0]
	}()
	for i, j := 0, 0; i < len(cache.rows) || j < len(dc.rows); {
		if len(s.rows) == pidshm.MaxRows {
			return fmt.Errorf("combined v6 PID SHM snapshot exceeds %d rows", pidshm.MaxRows)
		}
		var row pidshm.Row
		switch {
		case j == len(dc.rows) || (i < len(cache.rows) && cache.rows[i].PID < dc.rows[j].PID):
			row.Cachestat = &cache.rows[i]
			i++
		case i == len(cache.rows) || dc.rows[j].PID < cache.rows[i].PID:
			row.DCStat = &dc.rows[j]
			j++
		default:
			// A later start means this PID was reused. Preserve only rows
			// belonging to the newest observed task.
			if cache.rows[i].Start >= dc.rows[j].Start {
				row.Cachestat = &cache.rows[i]
			}
			if dc.rows[j].Start >= cache.rows[i].Start {
				row.DCStat = &dc.rows[j]
			}
			i++
			j++
		}
		s.rows = append(s.rows, row)
	}

	if s.writer == nil {
		w, err := s.open()
		if err != nil {
			return err
		}
		s.writer = w
	}
	if err := s.writer.Publish(pidshm.Snapshot{
		CachestatInterval: cache.interval,
		DCStatInterval:    dc.interval,
		Rows:              s.rows,
	}); err != nil {
		return err
	}

	// Own the successful rows across collector scans. Compacting a retained
	// slice in PID order also removes old generations permanently.
	cache.rows = s.cachestatData.rows[:0]
	dc.rows = s.dcstatData.rows[:0]
	for _, row := range s.rows {
		if row.Cachestat != nil {
			cache.rows = append(cache.rows, *row.Cachestat)
		}
		if row.DCStat != nil {
			dc.rows = append(dc.rows, *row.DCStat)
		}
	}
	clear(s.cachestatData.rows[min(len(cache.rows), len(s.cachestatData.rows)):])
	clear(s.dcstatData.rows[min(len(dc.rows), len(s.dcstatData.rows)):])
	if cache.interval == 0 {
		cache.rows = nil
	}
	if dc.interval == 0 {
		dc.rows = nil
	}
	s.cachestatData, s.dcstatData = cache, dc
	return nil
}

// invalidateOlderRows records verified PID reuse even when the new sample
// could not be committed. Other publications must stop carrying the old task.
func (s *Service) invalidateOlderRows(cache []pidshm.CachestatRow, dc []pidshm.DCStatRow) {
	s.cachestatData.rows = discardSuperseded(s.cachestatData.rows, cache, dc, func(row pidshm.CachestatRow) (uint32, uint64) {
		return row.PID, row.Start
	})
	s.dcstatData.rows = discardSuperseded(s.dcstatData.rows, cache, dc, func(row pidshm.DCStatRow) (uint32, uint64) {
		return row.PID, row.Start
	})
}

func discardSuperseded[T any](rows []T, cache []pidshm.CachestatRow, dc []pidshm.DCStatRow, identity func(T) (uint32, uint64)) []T {
	kept := rows[:0]
	for _, row := range rows {
		pid, start := identity(row)
		for len(cache) > 0 && cache[0].PID < pid {
			cache = cache[1:]
		}
		for len(dc) > 0 && dc[0].PID < pid {
			dc = dc[1:]
		}
		newerCache := len(cache) > 0 && cache[0].PID == pid && cache[0].Start > start
		newerDC := len(dc) > 0 && dc[0].PID == pid && dc[0].Start > start
		if !newerCache && !newerDC {
			kept = append(kept, row)
		}
	}
	clear(rows[len(kept):])
	return kept
}

func (s *Service) withdraw(cache sample[pidshm.CachestatRow], dc sample[pidshm.DCStatRow]) {
	if cache.interval == s.cachestatData.interval && dc.interval == s.dcstatData.interval {
		if cache.interval == 0 && dc.interval == 0 {
			s.closeWriter()
		}
		return
	}
	now := s.now()
	cache, dc = cache.fresh(now), dc.fresh(now)
	s.cachestatData, s.dcstatData = cache, dc
	if cache.interval == 0 && dc.interval == 0 {
		s.closeWriter()
		return
	}
	if err := s.publish(cache, dc); err != nil {
		// A failed withdrawal must retire the old flag. Restore the peer on
		// a fresh generation if possible, otherwise its next publish retries.
		s.closeWriter()
		_ = s.publish(cache, dc)
	}
}

// Cachestat identifies one generation of the singleton contributor.
type Cachestat struct {
	service     *Service
	updateEvery uint32
}

func (s *Service) StartCachestat(updateEvery int) (*Cachestat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, context.Canceled
	}
	if updateEvery <= 0 || uint64(updateEvery) > math.MaxUint32 {
		return nil, fmt.Errorf("invalid v6 PID SHM collection interval %d", updateEvery)
	}
	if s.cachestat != nil {
		s.withdraw(sample[pidshm.CachestatRow]{}, s.dcstatData)
	}
	s.cachestat = &Cachestat{service: s, updateEvery: uint32(updateEvery)}
	return s.cachestat, nil
}

func (c *Cachestat) Publish(rows []pidshm.CachestatRow) error {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachestat != c {
		return context.Canceled
	}
	now := s.now()
	err := s.publish(sample[pidshm.CachestatRow]{rows, c.updateEvery, now}, s.dcstatData.fresh(now))
	if err != nil {
		s.invalidateOlderRows(rows, nil)
	}
	return err
}

// Invalidate withdraws the snapshot after an incomplete PID read. The job
// keeps its probes and can publish a fresh generation on the next sample.
func (c *Cachestat) Invalidate() {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachestat == c {
		s.withdraw(sample[pidshm.CachestatRow]{}, s.dcstatData)
	}
}

func (c *Cachestat) Close() {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachestat == c {
		s.cachestat = nil
		s.withdraw(sample[pidshm.CachestatRow]{}, s.dcstatData)
	}
}

// DCStat identifies one generation of the singleton contributor.
type DCStat struct {
	service     *Service
	updateEvery uint32
}

func (s *Service) StartDCStat(updateEvery int) (*DCStat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, context.Canceled
	}
	if updateEvery <= 0 || uint64(updateEvery) > math.MaxUint32 {
		return nil, fmt.Errorf("invalid v6 PID SHM collection interval %d", updateEvery)
	}
	if s.dcstat != nil {
		s.withdraw(s.cachestatData, sample[pidshm.DCStatRow]{})
	}
	s.dcstat = &DCStat{service: s, updateEvery: uint32(updateEvery)}
	return s.dcstat, nil
}

func (d *DCStat) Publish(rows []pidshm.DCStatRow) error {
	s := d.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dcstat != d {
		return context.Canceled
	}
	now := s.now()
	err := s.publish(s.cachestatData.fresh(now), sample[pidshm.DCStatRow]{rows, d.updateEvery, now})
	if err != nil {
		s.invalidateOlderRows(nil, rows)
	}
	return err
}

// Invalidate withdraws an incomplete snapshot without stopping the contributor.
func (d *DCStat) Invalidate() {
	s := d.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dcstat == d {
		s.withdraw(s.cachestatData, sample[pidshm.DCStatRow]{})
	}
}

func (d *DCStat) Close() {
	s := d.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dcstat == d {
		s.dcstat = nil
		s.withdraw(s.cachestatData, sample[pidshm.DCStatRow]{})
	}
}
