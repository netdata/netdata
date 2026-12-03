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

type module int

const (
	cachestatModule module = iota
	dcstatModule
	fdModule
	socketModule
	moduleCount
)

// Service owns the single v6 segment across collector job replacements.
type Service struct {
	mu     sync.Mutex
	open   func() (pidshm.Writer, error)
	now    func() time.Time
	writer pidshm.Writer
	rows   []pidshm.Row

	active  [moduleCount]*generation
	samples samples
	stopped bool
}

func New() *Service {
	return &Service{open: pidshm.Open, now: time.Now}
}

func (s *Service) Run(ctx context.Context) {
	<-ctx.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	for _, g := range s.active {
		if g != nil {
			g.scan = scanObservations{}
		}
	}
	clear(s.active[:])
	s.samples = samples{}
	s.closeWriter()
}

func (s *Service) closeWriter() {
	if s.writer != nil {
		s.writer.Close()
		s.writer = nil
	}
	s.rows = nil
}

type sample[T any] struct {
	rows         []T
	interval     uint32
	reportErrors bool
	publishedAt  time.Time
}

func (s sample[T]) withCandidate(candidate sample[T], now time.Time) sample[T] {
	if candidate.interval > 0 {
		candidate.publishedAt = now
		return candidate
	}
	// Match the Agent readers' stale window independently for each contributor.
	if now.Sub(s.publishedAt) > (2*time.Duration(s.interval)+5)*time.Second {
		return sample[T]{}
	}
	return s
}

func (s sample[T]) retain(rows, previous []T) sample[T] {
	if s.interval == 0 {
		s.rows = nil
		return s
	}
	clear(previous[min(len(rows), len(previous)):])
	s.rows = rows
	return s
}

type samples struct {
	cache  sample[pidshm.CachestatRow]
	dc     sample[pidshm.DCStatRow]
	fd     sample[pidshm.FDRow]
	socket sample[pidshm.SocketRow]
}

func (s samples) withCandidate(candidate samples, now time.Time) samples {
	return samples{
		cache:  s.cache.withCandidate(candidate.cache, now),
		dc:     s.dc.withCandidate(candidate.dc, now),
		fd:     s.fd.withCandidate(candidate.fd, now),
		socket: s.socket.withCandidate(candidate.socket, now),
	}
}

func (s samples) intervals() [moduleCount]uint32 {
	return [moduleCount]uint32{s.cache.interval, s.dc.interval, s.fd.interval, s.socket.interval}
}

func (s samples) hasMetrics() bool {
	if len(s.dc.rows) > 0 || len(s.fd.rows) > 0 || len(s.socket.rows) > 0 {
		return true
	}
	for i := range s.cache.rows {
		if s.cache.rows[i].CT != 0 {
			return true
		}
	}
	return false
}

func (s samples) cursor() sampleCursor {
	return sampleCursor{s.cache.rows, s.dc.rows, s.fd.rows, s.socket.rows}
}

type sampleCursor struct {
	cache  []pidshm.CachestatRow
	dc     []pidshm.DCStatRow
	fd     []pidshm.FDRow
	socket []pidshm.SocketRow
}

func (c sampleCursor) empty() bool {
	return len(c.cache) == 0 && len(c.dc) == 0 && len(c.fd) == 0 && len(c.socket) == 0
}

// next consumes the lowest PID and returns only contributions for its newest observed task.
func (c *sampleCursor) next() (pid uint32, start uint64, row pidshm.Row) {
	pid = math.MaxUint32
	if len(c.cache) > 0 {
		pid = c.cache[0].PID
	}
	if len(c.dc) > 0 {
		pid = min(pid, c.dc[0].PID)
	}
	if len(c.fd) > 0 {
		pid = min(pid, c.fd[0].PID)
	}
	if len(c.socket) > 0 {
		pid = min(pid, c.socket[0].PID)
	}

	if len(c.cache) > 0 && c.cache[0].PID == pid {
		row.Cachestat = &c.cache[0]
		start = row.Cachestat.Start
		c.cache = c.cache[1:]
	}
	if len(c.dc) > 0 && c.dc[0].PID == pid {
		row.DCStat = &c.dc[0]
		start = max(start, row.DCStat.Start)
		c.dc = c.dc[1:]
	}
	if len(c.fd) > 0 && c.fd[0].PID == pid {
		row.FD = &c.fd[0]
		start = max(start, row.FD.Start)
		c.fd = c.fd[1:]
	}
	if len(c.socket) > 0 && c.socket[0].PID == pid {
		row.Socket = &c.socket[0]
		start = max(start, row.Socket.Start)
		c.socket = c.socket[1:]
	}

	if row.Cachestat != nil && row.Cachestat.Start < start {
		row.Cachestat = nil
	}
	if row.DCStat != nil && row.DCStat.Start < start {
		row.DCStat = nil
	}
	if row.FD != nil && row.FD.Start < start {
		row.FD = nil
	}
	if row.Socket != nil && row.Socket.Start < start {
		row.Socket = nil
	}
	return pid, start, row
}

// publish commits the candidate samples and only then retains their rows.
// Each input must be ordered by ascending PID.
func (s *Service) publish(data samples, observed map[uint32]uint64) error {
	defer func() {
		clear(s.rows)
		s.rows = s.rows[:0]
	}()
	for cursor := data.cursor(); !cursor.empty(); {
		pid, start, row := cursor.next()
		if observed != nil && observed[pid] > start {
			continue
		}
		// A zero-CT cachestat row participates in identity arbitration only.
		if row.Cachestat != nil && row.Cachestat.CT == 0 {
			row.Cachestat = nil
			if row == (pidshm.Row{}) {
				continue
			}
		}
		if len(s.rows) == pidshm.MaxRows {
			return fmt.Errorf("combined v6 PID SHM snapshot exceeds %d rows", pidshm.MaxRows)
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
		CachestatInterval: data.cache.interval,
		DCStatInterval:    data.dc.interval,
		FDInterval:        data.fd.interval,
		FDReportErrors:    data.fd.reportErrors,
		SocketInterval:    data.socket.interval,
		Rows:              s.rows,
	}); err != nil {
		return err
	}

	// Own the successful rows across collector scans. Compacting a retained
	// slice in PID order also removes old generations permanently.
	cache := s.samples.cache.rows[:0]
	dc := s.samples.dc.rows[:0]
	fd := s.samples.fd.rows[:0]
	socket := s.samples.socket.rows[:0]
	for _, row := range s.rows {
		if row.Cachestat != nil {
			cache = append(cache, *row.Cachestat)
		}
		if row.DCStat != nil {
			dc = append(dc, *row.DCStat)
		}
		if row.FD != nil {
			fd = append(fd, *row.FD)
		}
		if row.Socket != nil {
			socket = append(socket, *row.Socket)
		}
	}
	data.cache = data.cache.retain(cache, s.samples.cache.rows)
	data.dc = data.dc.retain(dc, s.samples.dc.rows)
	data.fd = data.fd.retain(fd, s.samples.fd.rows)
	data.socket = data.socket.retain(socket, s.samples.socket.rows)
	s.samples = data
	return nil
}

// invalidateOlderRows records verified PID reuse even when the new sample
// could not be committed. Other publications must stop carrying the old task.
func (s *Service) invalidateOlderRows(candidate samples) {
	cursor := candidate.cursor()
	s.samples.cache.rows = discardSuperseded(s.samples.cache.rows, cursor, func(row pidshm.CachestatRow) (uint32, uint64) {
		return row.PID, row.Start
	})
	s.samples.dc.rows = discardSuperseded(s.samples.dc.rows, cursor, func(row pidshm.DCStatRow) (uint32, uint64) {
		return row.PID, row.Start
	})
	s.samples.fd.rows = discardSuperseded(s.samples.fd.rows, cursor, func(row pidshm.FDRow) (uint32, uint64) {
		return row.PID, row.Start
	})
	s.samples.socket.rows = discardSuperseded(s.samples.socket.rows, cursor, func(row pidshm.SocketRow) (uint32, uint64) {
		return row.PID, row.Start
	})
}

func discardSuperseded[T any](rows []T, candidate sampleCursor, identity func(T) (uint32, uint64)) []T {
	kept := rows[:0]
	var candidatePID uint32
	var candidateStart uint64
	for _, row := range rows {
		pid, start := identity(row)
		for candidatePID < pid && !candidate.empty() {
			candidatePID, candidateStart, _ = candidate.next()
		}
		if candidatePID != pid || candidateStart <= start {
			kept = append(kept, row)
		}
	}
	clear(rows[len(kept):])
	return kept
}

func (s *Service) withdraw(m module) {
	remaining := s.samples
	switch m {
	case cachestatModule:
		remaining.cache = sample[pidshm.CachestatRow]{}
	case dcstatModule:
		remaining.dc = sample[pidshm.DCStatRow]{}
	case fdModule:
		remaining.fd = sample[pidshm.FDRow]{}
	case socketModule:
		remaining.socket = sample[pidshm.SocketRow]{}
	}

	if remaining.intervals() == s.samples.intervals() {
		if remaining.intervals() == ([moduleCount]uint32{}) {
			s.closeWriter()
		}
		return
	}
	remaining = remaining.withCandidate(samples{}, s.now())
	s.samples = remaining
	if remaining.intervals() == ([moduleCount]uint32{}) {
		s.closeWriter()
		return
	}
	if err := s.publish(remaining, nil); err != nil {
		// A failed withdrawal must retire the old flag. Restore the peers on
		// a fresh generation if possible, otherwise the next publish retries.
		s.closeWriter()
		_ = s.publish(remaining, nil)
	}
}

type generation struct {
	service     *Service
	module      module
	updateEvery uint32
	scan        scanObservations
}

// Keep peer start identities only while this contributor may still submit
// rows verified before those peers observed the replacement.
type scanObservations struct {
	active   bool
	overflow bool
	starts   map[uint32]uint64
}

func (s *scanObservations) record(pid uint32, start uint64) {
	previous, known := s.starts[pid]
	if s.overflow || start <= previous {
		return
	}
	if !known && len(s.starts) == pidshm.MaxRows {
		// The outstanding scan can retry without losing its retained deltas.
		s.overflow = true
		s.starts = nil
		return
	}
	if s.starts == nil {
		s.starts = make(map[uint32]uint64)
	}
	s.starts[pid] = start
}

func (s *Service) recordPeerObservations(source *generation, candidate samples) {
	var peers [moduleCount - 1]*scanObservations
	n := 0
	for _, g := range s.active {
		if g != nil && g != source && g.scan.active && !g.scan.overflow {
			peers[n] = &g.scan
			n++
		}
	}
	if n == 0 {
		return
	}
	switch source.module {
	case cachestatModule:
		recordNewIdentities(peers[:n], s.samples.cache.rows, candidate.cache.rows, func(row *pidshm.CachestatRow) (uint32, uint64) {
			return row.PID, row.Start
		})
	case dcstatModule:
		recordNewIdentities(peers[:n], s.samples.dc.rows, candidate.dc.rows, func(row *pidshm.DCStatRow) (uint32, uint64) {
			return row.PID, row.Start
		})
	case fdModule:
		recordNewIdentities(peers[:n], s.samples.fd.rows, candidate.fd.rows, func(row *pidshm.FDRow) (uint32, uint64) {
			return row.PID, row.Start
		})
	case socketModule:
		recordNewIdentities(peers[:n], s.samples.socket.rows, candidate.socket.rows, func(row *pidshm.SocketRow) (uint32, uint64) {
			return row.PID, row.Start
		})
	}
}

func recordNewIdentities[T any](peers []*scanObservations, previous, rows []T, identity func(*T) (uint32, uint64)) {
	var previousPID uint32
	var previousStart uint64
	for j := range rows {
		pid, start := identity(&rows[j])
		for previousPID < pid && len(previous) > 0 {
			previousPID, previousStart = identity(&previous[0])
			previous = previous[1:]
		}
		// If we saw this task before a peer scan started, that scan could
		// only see this task or a newer one. Otherwise, we recorded the
		// previous observation on that scan already.
		if previousPID == pid && previousStart >= start {
			continue
		}
		for _, scan := range peers {
			scan.record(pid, start)
		}
	}
}

func (s *Service) start(g *generation, updateEvery int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return context.Canceled
	}
	if updateEvery <= 0 || uint64(updateEvery) > math.MaxUint32 {
		return fmt.Errorf("invalid v6 PID SHM collection interval %d", updateEvery)
	}
	if previous := s.active[g.module]; previous != nil {
		previous.scan = scanObservations{}
		s.withdraw(g.module)
	}
	g.updateEvery = uint32(updateEvery)
	s.active[g.module] = g
	return nil
}

// BeginScan tracks one scan from before its first task identity read through
// its Publish call. The contributor scans serially and defers the returned
// function to release tracking if the scan exits early.
func (g *generation) BeginScan() func() {
	s := g.service
	s.mu.Lock()
	if s.active[g.module] == g {
		g.scan.active = true
	}
	s.mu.Unlock()
	return g.endScan
}

func (g *generation) endScan() {
	s := g.service
	s.mu.Lock()
	g.scan = scanObservations{}
	s.mu.Unlock()
}

func (g *generation) publish(candidate samples) error {
	s := g.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[g.module] != g {
		return context.Canceled
	}
	scan := g.scan
	g.scan = scanObservations{}
	// A verified peer observation is useful even if the snapshot fails to write.
	s.recordPeerObservations(g, candidate)
	if scan.overflow && candidate.hasMetrics() {
		s.invalidateOlderRows(candidate)
		return fmt.Errorf("v6 PID SHM scan overlapped more than %d peer task identities", pidshm.MaxRows)
	}
	err := s.publish(s.samples.withCandidate(candidate, s.now()), scan.starts)
	if err != nil {
		s.invalidateOlderRows(candidate)
	}
	return err
}

// Invalidate withdraws an incomplete snapshot without stopping the contributor.
func (g *generation) Invalidate() {
	s := g.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[g.module] == g {
		s.withdraw(g.module)
	}
}

// Close withdraws a contributor and prevents it from publishing again.
func (g *generation) Close() {
	s := g.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active[g.module] == g {
		g.scan = scanObservations{}
		s.active[g.module] = nil
		s.withdraw(g.module)
	}
}

// Cachestat identifies one generation of the singleton contributor.
type Cachestat struct{ generation }

func (s *Service) StartCachestat(updateEvery int) (*Cachestat, error) {
	c := &Cachestat{generation: generation{service: s, module: cachestatModule}}
	if err := s.start(&c.generation, updateEvery); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Cachestat) Publish(rows []pidshm.CachestatRow) error {
	return c.publish(samples{cache: sample[pidshm.CachestatRow]{rows: rows, interval: c.updateEvery}})
}

// DCStat identifies one generation of the singleton contributor.
type DCStat struct{ generation }

func (s *Service) StartDCStat(updateEvery int) (*DCStat, error) {
	d := &DCStat{generation: generation{service: s, module: dcstatModule}}
	if err := s.start(&d.generation, updateEvery); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DCStat) Publish(rows []pidshm.DCStatRow) error {
	return d.publish(samples{dc: sample[pidshm.DCStatRow]{rows: rows, interval: d.updateEvery}})
}

// FD identifies one generation of the singleton contributor.
type FD struct {
	generation
	reportErrors bool
}

func (s *Service) StartFD(updateEvery int, reportErrors bool) (*FD, error) {
	f := &FD{
		generation:   generation{service: s, module: fdModule},
		reportErrors: reportErrors,
	}
	if err := s.start(&f.generation, updateEvery); err != nil {
		return nil, err
	}
	return f, nil
}

func (f *FD) Publish(rows []pidshm.FDRow) error {
	return f.publish(samples{fd: sample[pidshm.FDRow]{rows: rows, interval: f.updateEvery, reportErrors: f.reportErrors}})
}

// Socket identifies one generation of the singleton contributor.
type Socket struct{ generation }

func (s *Service) StartSocket(updateEvery int) (*Socket, error) {
	socket := &Socket{generation: generation{service: s, module: socketModule}}
	if err := s.start(&socket.generation, updateEvery); err != nil {
		return nil, err
	}
	return socket, nil
}

func (s *Socket) Publish(rows []pidshm.SocketRow) error {
	return s.publish(samples{socket: sample[pidshm.SocketRow]{rows: rows, interval: s.updateEvery}})
}
