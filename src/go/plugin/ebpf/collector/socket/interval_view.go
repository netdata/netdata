// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"context"
	"sync/atomic"
)

type intervalPublication[T any] struct {
	ctx  context.Context
	view *T
}

type intervalPublisher[T any] struct {
	current atomic.Pointer[intervalPublication[T]]
}

func (p *intervalPublisher[T]) publish(ctx context.Context, view *T) {
	p.current.Store(&intervalPublication[T]{
		ctx:  ctx,
		view: view,
	})
}

func (p *intervalPublisher[T]) clear() { p.current.Store(nil) }

// Load fences a publication against cancellation even when Collect races with Run's exit.
func (p *intervalPublisher[T]) Load() *T {
	sample := p.current.Load()
	if sample == nil || sample.ctx.Err() != nil {
		return nil
	}
	return sample.view
}
