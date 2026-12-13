// SPDX-License-Identifier: GPL-3.0-or-later

// Package chartbatch carries borrowed update headers between the planner and emitter.
package chartbatch

// Update wraps an action so a pointer into a buffer can carry the action kind.
// Its distinct type keeps it separate from pointers supplied by public plan callers.
type Update[A interface{ Kind() K }, K any] struct {
	Action A
}

func (u *Update[A, K]) Kind() K { return u.Action.Kind() }

// Buffer belongs to one serial emitter. Its slots are valid only during emission.
type Buffer[A interface{ Kind() K }, K any] []Update[A, K]
