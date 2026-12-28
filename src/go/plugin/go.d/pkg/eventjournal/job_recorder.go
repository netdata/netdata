// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// ErrJournalReplaced means a reader could not confirm the stream or a
// recorder needs to reopen it and resume from its last durable row.
var ErrJournalReplaced = errors.New("the journal was closed and has to be opened again")

// JobRecorder grants one job exclusive write access until Release. Use it
// from one producer. After a write or flush error call Open before writing again.
type JobRecorder[T any] struct {
	Stream  JobStream[T]
	slot    *jobSlot[T]
	policy  Policy
	binding *jobBinding
}

// A successful Open acknowledges exactly one writer lifetime. Holding this
// identity after release doesn't retain the writer or its queue.
type jobBinding struct {
	host Host
}

// Record waits for Run, then opens the job's stream with its current limits.
// The producer must call Release when it stops.
func (s *JobStore[T]) Record(ctx context.Context, job string, policy Policy) (*JobRecorder[T], error) {
	if job == "" || policy.MaxSize == 0 || policy.MaxDuration <= 0 {
		return nil, errors.New("eventjournal: job name and finite retention limits required")
	}
	select {
	case <-s.running:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	slot, err := s.acquire(ctx, JobStreamName(job), true)
	if err != nil {
		return nil, err
	}
	if slot.owner.Load() != nil {
		slot.unlock()
		return nil, ErrStreamBusy
	}
	r := &JobRecorder[T]{
		Stream: JobStream[T]{
			Job:   job,
			dir:   slot.dir,
			store: s,
		},
		slot:   slot,
		policy: policy,
	}
	slot.owner.Store(r)
	err = await(ctx, func() error {
		defer slot.unlock()
		// A canceled predecessor may have released before its close could run.
		if err := slot.close(); err != nil {
			return err
		}
		if err := r.open(ctx); err != nil {
			return err
		}
		r.binding = slot.binding
		return nil
	})
	if err != nil {
		_ = r.Release(ctx)
		return nil, err
	}
	return r, nil
}

// Release ends ownership immediately. Closing must wait for any outstanding
// operation even if cancellation lets the caller return sooner. A successor
// that wins the reservation closes the old writer itself before recovery.
func (r *JobRecorder[T]) Release(ctx context.Context) error {
	if !r.slot.owner.CompareAndSwap(r, nil) {
		return nil
	}
	return await(ctx, func() error {
		slot := r.slot
		slot.busy <- struct{}{}
		defer slot.unlock()
		if slot.owner.Load() != nil {
			return nil
		}
		err := slot.close()
		if err != nil {
			r.Stream.store.Warningf("closing journal %s: %v", slot.dir, err)
		}
		return err
	})
}

func (o *jobSlot[T]) close() error {
	if o.writer == nil {
		return nil
	}
	writer := o.writer
	o.writer = nil
	o.binding = nil
	err := writer.Close()
	o.confirmed = err == nil
	return err
}

// A background sync or retention failure can stop a worker between writes.
// Close reports that failure and releases the lease. A live worker needs no flush.
func (o *jobSlot[T]) closeFailed() error {
	if o.writer != nil && o.writer.failure() != nil {
		return o.close()
	}
	return nil
}

func (o *jobSlot[T]) flush() error {
	if err := o.writer.Flush(); err != nil {
		_ = o.close()
		return err
	}
	return nil
}

func (r *JobRecorder[T]) open(ctx context.Context) error {
	if err := r.Stream.store.restrictRoot(); err != nil {
		return err
	}
	cfg := &r.Stream.store.cfg
	host, err := cfg.Host.Fresh()
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// After the lease is acquired an open can change the journal. Finish it
	// under the reservation even if the caller has stopped waiting. Release
	// then archives the result, leaving the stream readable.
	writer, err := openWriter(context.WithoutCancel(ctx), WriterConfig[T]{
		Dir:                 r.slot.dir,
		Source:              cfg.Source,
		Policy:              r.policy,
		UniqueOwnerRealtime: true,
		Host:                host,
		Encoder:             cfg.NewEncoder(),
		QueueCapacity:       cfg.QueueCapacity,
		Name:                cfg.Source,
	}, sinkOpen{
		mode:          sdkjournal.LogOpenEager,
		resolvePolicy: r.saveLimits,
		archiveCache:  &r.slot.archiveCache,
	})
	if err != nil {
		return err
	}
	if err := writer.Start(); err != nil {
		return errors.Join(err, writer.Close())
	}
	r.slot.writer = writer
	r.slot.binding = &jobBinding{
		host: host,
	}
	return nil
}

// Open reports whether the writer changed and the producer must resume
// from disk. Recovery can set damaged files aside.
func (r *JobRecorder[T]) Open(ctx context.Context) (bool, error) {
	var binding *jobBinding
	err := r.run(ctx, func() error {
		if err := r.slot.closeFailed(); err != nil {
			return err
		}
		if r.slot.writer == nil {
			if err := r.open(ctx); err != nil {
				return err
			}
		}
		binding = r.slot.binding
		return nil
	})
	if err != nil {
		return false, err
	}
	reopened := binding != r.binding
	r.binding = binding
	return reopened, nil
}

// MonotonicUsec supplies one timestamp per batch from the bound host.
func (r *JobRecorder[T]) MonotonicUsec() uint64 { return r.binding.host.MonotonicUsec() }

// Write queues a batch in order, flushing when the queue fills.
// On error a prefix can be durable. Do not reuse entries after submission.
func (r *JobRecorder[T]) Write(ctx context.Context, entries ...T) error {
	return r.use(ctx, func(w *Writer[T]) error {
		for _, entry := range entries {
			err := w.Write(entry)
			if errors.Is(err, ErrQueueFull) {
				if err = w.Flush(); err == nil {
					err = w.Write(entry)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Flush confirms all queued entries for this recorder's writer.
func (r *JobRecorder[T]) Flush(ctx context.Context) error { return r.use(ctx, (*Writer[T]).Flush) }

func (r *JobRecorder[T]) run(ctx context.Context, f func() error) error {
	slot, err := r.Stream.store.acquire(ctx, filepath.Base(r.Stream.dir), false)
	if err != nil {
		return err
	}
	if slot == nil {
		return ErrClosed
	}
	if slot.owner.Load() != r {
		slot.unlock()
		return ErrClosed
	}
	return await(ctx, func() error {
		defer slot.unlock()
		return f()
	})
}

func (r *JobRecorder[T]) use(ctx context.Context, f func(*Writer[T]) error) error {
	return r.run(ctx, func() error {
		if r.slot.binding != r.binding {
			return ErrJournalReplaced
		}
		if err := f(r.slot.writer); err != nil {
			_ = r.slot.close()
			return err
		}
		return nil
	})
}

// Only the operation may release its stream reservation, even when a
// stalled disk outlives the caller's shutdown deadline.
func await(ctx context.Context, f func() error) error {
	done := make(chan error, 1)
	go func() {
		err := errors.New("internal error")
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("internal error: %v", v)
			}
			done <- err
		}()

		err = f()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
