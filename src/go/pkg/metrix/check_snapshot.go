// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import "context"

// CheckSnapshot learns applicability and row membership without publishing samples.
// Pass the store that owns the instruments used by observe. The caller must have
// exclusive use of the store until both synchronous callbacks finish.
// A read error skips observation. An error or panic rolls back membership changes.
// Keep ordinary sample writes in Collect.
func CheckSnapshot[S any](
	ctx context.Context, store CollectorStore,
	read func(context.Context) (S, error),
	observe func(S) error,
) error {
	return runCheck(store, func() error {
		snapshot, err := read(ctx)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := observe(snapshot); err != nil {
			return err
		}
		return ctx.Err()
	})
}

// runCheck stages membership changes for the duration of a synchronous check.
// Only a successful check commits applicability and row membership.
// Ordinary writes remain disabled and collection clocks stay unchanged.
func runCheck(store CollectorStore, check func() error) error {
	managed, ok := asManagedStore(store)
	if !ok {
		panic("metrix: CheckSnapshot requires a cycle-managed store")
	}
	c := managed.core
	c.mu.Lock()
	if c.active != nil || c.checkMembers != nil {
		c.mu.Unlock()
		panic(errCycleActive)
	}
	c.checkMembers = []cycleMember{}
	c.mu.Unlock()

	commit := false
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		for _, member := range c.checkMembers {
			member.endMembership(commit)
		}
		c.checkMembers = nil
	}()
	if err := check(); err != nil {
		return err
	}
	if err := validateMembers(c.checkMembers); err != nil {
		return err
	}
	commit = true
	return nil
}
