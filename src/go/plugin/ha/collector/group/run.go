// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// Run holds the group runtime. The member has no peers to wait for, so it takes
// the active role at once with a new takeover epoch, made durable before the group
// is reported ready. It returns only when the job stops.
func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	epoch, err := takeOver(c.deps.StateDir, c.Name)
	if err != nil {
		return err
	}
	local := status.MemberState{
		Member: c.deps.Member,
		Role:   status.RoleActive,
		Epoch:  epoch,
		Since:  c.now(),
	}
	publication := c.deps.Registry.Publish(c.Name, []status.MemberState{local})
	defer publication.Close()

	c.mu.Lock()
	c.local = &local
	c.mu.Unlock()
	// A collection admitted just before the stop can still run after Run returns;
	// it must not report a role the member no longer holds.
	defer func() {
		c.mu.Lock()
		c.local = nil
		c.mu.Unlock()
	}()
	c.Infof("group %s: member %s took the active role with takeover epoch %d", c.Name, local.Name, epoch)

	ready()
	<-ctx.Done()
	return nil
}

func (c *Collector) localState() (status.MemberState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.local == nil {
		return status.MemberState{}, false
	}
	return *c.local, true
}
