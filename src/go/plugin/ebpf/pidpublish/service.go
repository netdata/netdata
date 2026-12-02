// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidpublish owns the development plugin's v6 PID publisher.
package pidpublish

import (
	"context"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
)

// Service owns the single v6 segment across collector job replacements.
type Service struct {
	mu        sync.Mutex
	open      func(int) (pidshm.Writer, error)
	writer    pidshm.Writer
	cachestat *Cachestat
	stopped   bool
}

func New() *Service {
	return &Service{open: pidshm.Open}
}

func (s *Service) Run(ctx context.Context) {
	<-ctx.Done()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	s.cachestat = nil
	s.closeWriter()
}

func (s *Service) closeWriter() {
	if s.writer != nil {
		s.writer.Close()
		s.writer = nil
	}
}

// Cachestat identifies one generation of the singleton contributor.
type Cachestat struct {
	service     *Service
	updateEvery int
}

func (s *Service) StartCachestat(updateEvery int) (*Cachestat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return nil, context.Canceled
	}
	s.closeWriter()
	s.cachestat = &Cachestat{service: s, updateEvery: updateEvery}
	return s.cachestat, nil
}

func (c *Cachestat) Publish(rows []pidshm.CachestatRow) error {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachestat != c {
		return context.Canceled
	}
	if s.writer == nil {
		w, err := s.open(c.updateEvery)
		if err != nil {
			return err
		}
		s.writer = w
	}
	return s.writer.Publish(rows)
}

// Invalidate withdraws the snapshot after an incomplete PID read. The job
// keeps its probes and can publish a fresh generation on the next sample.
func (c *Cachestat) Invalidate() {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachestat == c {
		s.closeWriter()
	}
}

func (c *Cachestat) Close() {
	s := c.service
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cachestat == c {
		s.cachestat = nil
		s.closeWriter()
	}
}
