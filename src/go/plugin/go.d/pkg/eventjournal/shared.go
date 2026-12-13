// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
)

// SharedWriterConfig configures a SharedWriter.
type SharedWriterConfig[T any] struct {
	// Writer configures the stream. Leave Writer.Host nil: Host supplies it on every open. Writer.OnFailure MUST NOT
	// block or call the SharedWriter: it runs on the stream worker, which Write and Close wait for, or on a goroutine
	// that holds the SharedWriter lock.
	Writer WriterConfig[T]
	// Host loads the host identity on every open, normally (*HostIdentity).Fresh. Required. Producers never see the
	// stream's host, so they stamp monotonic time from (*HostIdentity).CachedFallback; one process runs in one boot.
	Host func() (Host, error)
}

// SharedWriter is one stream written by several producers of a process, such as every job of one collector. The
// stream does not follow producer lifecycles: it opens on the first Write (or OpenExisting) and stays open until
// Close, normally called once at plugin shutdown. After the stream fails, the next Write replaces it.
//
// Write, OpenExisting and Close are safe for concurrent use. They share one lock, so a Write that opens the stream
// makes other producers wait.
type SharedWriter[T any] struct {
	cfg  WriterConfig[T]
	host func() (Host, error)

	mu     sync.Mutex
	writer *Writer[T]
	closed bool
}

// NewSharedWriter returns a writer that opens nothing until the first Write or OpenExisting.
func NewSharedWriter[T any](cfg SharedWriterConfig[T]) *SharedWriter[T] {
	if cfg.Host == nil {
		panic("eventjournal: nil shared writer host source")
	}
	if cfg.Writer.Host != nil {
		panic("eventjournal: shared writer gets its host from SharedWriterConfig.Host")
	}
	return &SharedWriter[T]{
		cfg:  cfg.Writer,
		host: cfg.Host,
	}
}

// Write enqueues entry under the rules of Writer.Write, first opening the stream when none is open or the open one
// failed. Opening loads the host identity, takes the stream lease and may verify a journal left open by an earlier
// process or by the replaced writer, so this call can block. ctx bounds only that open, including the verify: pass a
// context without a short per-cycle deadline. The worker failure itself was already reported through OnFailure.
func (s *SharedWriter[T]) Write(ctx context.Context, entry T) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrClosed
	}
	if s.writer != nil {
		err := s.writer.Write(entry)
		// Decide by the worker state, not the error: a failure error may itself wrap ErrQueueFull.
		if err == nil || s.writer.failure() == nil {
			return err
		}
		// Only a worker failure gets here. Close returns that failure again, joined with any close error, and always
		// releases the lease. The close result is dropped: a problem it leaves on disk fails the reopen below.
		_ = s.writer.Close()
		s.writer = nil
	}
	if err := s.open(ctx); err != nil {
		return err
	}
	return s.writer.Write(entry)
}

// OpenExisting opens the stream when its directory already exists, so retention runs after a restart even when no
// producer writes. Call it once at process start. It returns nil without creating anything or loading the host
// identity when the directory is missing, nil when a writer is open (a failed one is replaced by the next Write), and
// ErrClosed after Close.
func (s *SharedWriter[T]) OpenExisting(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return ErrClosed
	}
	if s.writer != nil {
		return nil
	}
	if _, err := os.Stat(s.cfg.Dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat journal stream %s: %w", s.cfg.Dir, err)
	}
	return s.open(ctx)
}

// Close writes the queued entries, syncs and closes the stream, and returns its result. Later calls return nil;
// Write and OpenExisting return ErrClosed.
func (s *SharedWriter[T]) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil
	}
	s.closed = true
	if s.writer == nil {
		return nil
	}
	err := s.writer.Close()
	s.writer = nil
	return err
}

func (s *SharedWriter[T]) open(ctx context.Context) error {
	host, err := s.host()
	if err != nil {
		return err
	}
	cfg := s.cfg
	cfg.Host = host
	w, err := OpenWriter(ctx, cfg)
	if err != nil {
		return err
	}
	_ = w.Start() // Start fails only on a closed writer.
	s.writer = w
	return nil
}
