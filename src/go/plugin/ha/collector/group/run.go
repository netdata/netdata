// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hashicorp/memberlist"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// Network status of the local member, shown in the status Function.
const (
	statusNoListener = "no listener"
	statusListening  = "listening"
)

// localState is what the running runtime reports to Collect.
type localState struct {
	role          status.Role
	epoch         uint64
	members       map[status.Membership]int
	activeMembers int
}

// Run holds the group runtime until the job stops. It decides the local member's role with the decision core:
// with peers through the group's listener, or alone when the group has none, in which case the member takes the
// active role at once. A takeover epoch is durable before it is advertised or reported, and the first decision is
// made before the group is reported ready. Run returns early only when the group's state cannot be trusted or
// written; a network failure never ends it.
func (c *Collector) Run(ctx context.Context, ready func()) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.network != nil {
		if err := c.deps.Listeners.Claim(c.network.Listen, c.Name); err != nil {
			return err
		}
		defer c.deps.Listeners.Release(c.network.Listen, c.Name)
	}
	epoch, err := loadEpoch(c.deps.StateDir, c.Name)
	if err != nil {
		return err
	}
	core, resumed, err := c.newCore(epoch)
	if err != nil {
		return err
	}
	r := &groupRuntime{
		c:         c,
		core:      core,
		persisted: epoch,
		promoteCh: make(chan struct{}, 1),
		role:      resumed.role,
		roleSince: resumed.roleSince,
		status:    statusNoListener,
	}
	if c.network == nil {
		// A group of one has nobody to wait for.
		core.Promote()
	} else {
		cfg := *c.network
		if c.newTransport != nil {
			cfg.NewTransport = c.newTransport(cfg.Listen)
		}
		if r.membership, err = peer.New(cfg); err != nil {
			return err
		}
	}
	r.publication = c.deps.Registry.Publish(c.Name, nil, r.requestPromote)
	defer r.publication.Close()
	defer c.setLocal(nil)

	if err := r.evaluate(); err != nil {
		return err
	}
	retry := r.startNetwork()
	if r.membership != nil {
		// Publish the listener status and the advertised address; the decision does not change.
		if err := r.evaluate(); err != nil {
			r.stop(false)
			return err
		}
	}
	ready()

	timer := time.NewTimer(0)
	defer timer.Stop()
	r.schedule(timer)
	for {
		var changes <-chan struct{}
		if r.membership != nil {
			changes = r.membership.Changes()
		}
		select {
		case <-ctx.Done():
			r.stop(true)
			return nil
		case <-changes:
		case <-r.promoteCh:
			r.core.Promote()
		case <-timer.C:
		case <-retry:
			retry = r.startNetwork()
		}
		if err := r.evaluate(); err != nil {
			r.stop(false)
			return err
		}
		r.schedule(timer)
	}
}

// newCore resumes the member's state left by the group's previous runtime in this process, or starts pending. It
// also returns what that runtime left when its state is resumed, so the reported role keeps its start time; empty
// otherwise.
func (c *Collector) newCore(epoch uint64) (*decision.Core, handoff, error) {
	cfg := decision.Config{
		Self:     c.deps.Member.ID,
		HoldDown: c.HoldDown.Duration(),
		// No local consumer takes leases yet, so any positive duration serves.
		LeaseTTL: c.HoldDown.Duration(),
	}
	now := c.now()
	// A snapshot whose epoch is not the persisted one is not this member's latest state.
	if ho, ok := c.deps.Handoffs.Take(c.Name, c.deps.Member.ID); ok && ho.snapshot.Epoch() == epoch {
		core, err := decision.Resume(cfg, ho.snapshot, now)
		if !decision.Resumes(ho.snapshot, cfg, now) {
			ho = handoff{}
		}
		return core, ho, err
	}
	core, err := decision.New(cfg, epoch, now)
	return core, handoff{}, err
}

type groupRuntime struct {
	c           *Collector
	core        *decision.Core
	membership  *peer.Membership // nil for a group without a listener
	publication *status.Publication
	promoteCh   chan struct{}

	persisted uint64
	decision  decision.Decision
	// role is the role reported since roleSince; a resumed runtime starts with its predecessor's.
	role      decision.State
	roleSince time.Time
	status    string
}

func (r *groupRuntime) requestPromote() {
	select {
	case r.promoteCh <- struct{}{}:
	default:
	}
}

// startNetwork opens the listener. On failure it returns a channel that fires when to try again.
func (r *groupRuntime) startNetwork() <-chan time.Time {
	if r.membership == nil {
		return nil
	}
	c := r.c
	if err := r.membership.Start(); err != nil {
		r.status = fmt.Sprintf("listener error: %v", err)
		c.Limit("ha-group-listener:"+c.Name, 1, time.Minute).Warningf("group %s: %v", c.Name, err)
		return time.After(c.FailureTimeout.Duration())
	}
	r.status = statusListening
	c.Infof("group %s: listening on %s", c.Name, c.Listen)
	return nil
}

func (r *groupRuntime) evaluate() error {
	c := r.c
	now := c.now()
	var view peer.View
	var peers []decision.Member
	if r.membership != nil {
		view = r.membership.View()
		for _, p := range view.Peers {
			if p.State == peer.Alive {
				peers = append(peers, p.Advertised)
			}
		}
	}
	d := r.core.Evaluate(now, peers)
	if d.PersistEpoch {
		if err := storeEpoch(c.deps.StateDir, c.Name, r.persisted, d.Self.Epoch); err != nil {
			return err
		}
		r.persisted = d.Self.Epoch
	}
	if r.membership != nil {
		if err := r.membership.Advertise(d.Self); err != nil {
			c.Limit("ha-group-advertise:"+c.Name, 1, time.Minute).Warningf("group %s: advertise: %v", c.Name, err)
		}
	}
	// A takeover starts a new term even when the role it replaces, carried over from a stopped runtime, was active.
	if r.roleSince.IsZero() || d.Self.State != r.role || d.PersistEpoch {
		r.role = d.Self.State
		r.roleSince = now
		// A public message keeps the line as written when the job's configuration holds a secret reference, which
		// replaces every other line the group logs. No value in it can be a configured secret: a reference needs ':',
		// which job names reject; the member name is the Agent's host name; the role and the epoch are code values.
		line := fmt.Sprintf("group %s: member %s is %s with takeover epoch %d", c.Name, c.deps.Member.Name,
			d.Self.State, d.Self.Epoch)
		c.Info(dyncfg.NewPublicError(line, errors.New(line)))
	}
	r.decision = d
	r.publication.Update(r.rows(view))
	c.setLocal(r.localState(view))
	return nil
}

// schedule arms the timer for the decision's next evaluation, or stops it when none is due.
func (r *groupRuntime) schedule(timer *time.Timer) {
	timer.Stop()
	if at := r.decision.NextEvaluation; !at.IsZero() {
		timer.Reset(max(at.Sub(r.c.now()), 0))
	}
}

// stop withdraws the group's status first, so ha-takeover refuses the group while it leaves; a request that arrives
// together with the stop can still be acknowledged and dropped. With handOver it leaves the member's state for the
// group's next runtime. Then it leaves the group.
func (r *groupRuntime) stop(handOver bool) {
	c := r.c
	r.publication.Close()
	if handOver {
		c.deps.Handoffs.Put(c.Name, c.deps.Member.ID, handoff{
			snapshot:  r.core.Snapshot(c.now()),
			role:      r.role,
			roleSince: r.roleSince,
		})
	}
	if r.membership != nil {
		r.membership.Stop(true)
	}
}

func (r *groupRuntime) rows(view peer.View) []status.MemberState {
	c := r.c
	// The address peers use once the listener runs; before that, the configured one.
	var address string
	if r.membership != nil {
		address = r.membership.Address()
	}
	if address == "" {
		address = c.Advertise
	}
	if address == "" {
		address = c.Listen
	}
	rows := []status.MemberState{{
		Member:     c.deps.Member,
		Address:    address,
		Local:      true,
		Membership: status.MembershipAlive,
		Role:       role(r.decision.Self.State),
		Epoch:      r.decision.Self.Epoch,
		Since:      r.roleSince,
		Status:     r.status,
	}}
	for _, p := range view.Peers {
		row := status.MemberState{
			Member: status.Member{
				ID:   p.ID,
				Name: p.Name,
			},
			Address:    p.Address,
			Membership: membership(p.State),
			Epoch:      p.Advertised.Epoch,
			Since:      p.Since,
		}
		if p.State == peer.Alive {
			row.Role = role(p.Advertised.State)
		}
		rows = append(rows, row)
	}
	for _, entry := range view.Unreached {
		rows = append(rows, status.MemberState{
			Address:    entry,
			Membership: status.MembershipFailed,
		})
	}
	return rows
}

func (r *groupRuntime) localState(view peer.View) *localState {
	members := map[status.Membership]int{
		status.MembershipAlive: 1,
	}
	for _, p := range view.Peers {
		members[membership(p.State)]++
	}
	members[status.MembershipFailed] += len(view.Unreached)
	return &localState{
		role:          role(r.decision.Self.State),
		epoch:         r.decision.Self.Epoch,
		members:       members,
		activeMembers: len(r.decision.ActiveMembers),
	}
}

func role(s decision.State) status.Role {
	switch s {
	case decision.StateActive:
		return status.RoleActive
	case decision.StateStandby:
		return status.RoleStandby
	default:
		return status.RolePending
	}
}

func membership(s peer.MemberState) status.Membership {
	switch s {
	case peer.Alive:
		return status.MembershipAlive
	case peer.Left:
		return status.MembershipLeft
	default:
		return status.MembershipFailed
	}
}

func (c *Collector) setLocal(s *localState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.local = s
}

func (c *Collector) localState() (localState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.local == nil {
		return localState{}, false
	}
	return *c.local, true
}

// transportFactory creates a peer transport for a listen address; tests use it to inject network faults.
type transportFactory func(listen string) func() (memberlist.NodeAwareTransport, error)
