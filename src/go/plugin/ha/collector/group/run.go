// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/memberlist"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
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
	units         unitCounts
}

// unitCounts sums up the units of the group as the local member sees them.
type unitCounts struct {
	ownedHere       int
	ownedElsewhere  int
	noOwner         int
	singleCandidate int
	sharedNode      int
}

// Run holds the group runtime until the job stops. It decides the local member's role and the owner of every unit
// with the decision core: with peers through the group's listener, or alone when the group has none, in which case
// the member takes the active role at once. The units are those the local consumers hold leases on in the ownership
// service; every decision is published there as the answers to the consumers. A takeover epoch is durable before
// it is advertised, reported or answered, and the first decision is made before the group is reported ready. Run returns early only when the group's state cannot be trusted or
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
		unitsCh:   make(chan struct{}, 1),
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
	r.ownership = c.deps.Ownership.Register(c.Name, r.requestUnits)
	defer r.ownership.Close()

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
		case <-r.unitsCh:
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
	ownership   *ownersvc.Registration
	promoteCh   chan struct{}
	unitsCh     chan struct{}

	persisted uint64
	decision  decision.Decision
	// units is the local unit list the decision was made with.
	units ownersvc.Units
	// sharedLogged is the shared-node report last logged, so it is logged once per change.
	sharedLogged string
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

// requestUnits asks for an evaluation because the local unit list changed.
func (r *groupRuntime) requestUnits() {
	select {
	case r.unitsCh <- struct{}{}:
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
	units := r.ownership.Units(now)
	r.core.SetUnits(units.IDs())
	d := r.core.Evaluate(now, peers)
	if d.PersistEpoch {
		if err := storeEpoch(c.deps.StateDir, c.Name, r.persisted, d.Self.Epoch); err != nil {
			return err
		}
		r.persisted = d.Self.Epoch
	}
	if r.membership != nil {
		if err := r.membership.Advertise(d.Self, unitNodes(units)); err != nil {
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
	r.ownership.Publish(units.Version, answers(d, units))
	r.decision = d
	r.units = units
	shared := sharedNodeUnits(units, view)
	r.logSharedNodes(shared)
	r.publication.Update(r.rows(view), r.unitRows(view))
	c.setLocal(r.localState(view, shared))
	return nil
}

// answers maps the decision to the answer every local consumer of a unit gets.
func answers(d decision.Decision, units ownersvc.Units) map[string]ownership.Status {
	out := make(map[string]ownership.Status, len(units.Units))
	for _, lu := range units.Units {
		if u, ok := d.Unit(lu.ID); ok {
			out[lu.ID] = answer(d.Self.ID, u.Owner)
		}
	}
	return out
}

// answer is what the local consumers of a unit are told for its owner. Without an owner, which happens only while
// no active member is visible, they keep their current state: a member that starts claims nothing, and a restarted
// coordinator does not stop the units its consumers still collect.
func answer(self, owner string) ownership.Status {
	switch owner {
	case self:
		return ownership.StatusOwned
	case "":
		return ownership.StatusPending
	default:
		return ownership.StatusStandby
	}
}

// unitNodes returns the node of every local unit that reported one, for the peers.
func unitNodes(units ownersvc.Units) map[string]peer.NodeID {
	var nodes map[string]peer.NodeID
	for _, u := range units.Units {
		if u.Node == (ownersvc.NodeID{}) {
			continue
		}
		if nodes == nil {
			nodes = make(map[string]peer.NodeID)
		}
		nodes[u.ID] = peer.NodeID(u.Node)
	}
	return nodes
}

// sharedNodeUnits returns, sorted, the units that report into a node another unit also reports into, as the local
// member and its alive peers know the units' nodes. Such units are most likely one target configured twice under
// different identities, so they are collected twice.
func sharedNodeUnits(units ownersvc.Units, view peer.View) []string {
	byNode := make(map[peer.NodeID]map[string]bool)
	add := func(unit string, node peer.NodeID) {
		if byNode[node] == nil {
			byNode[node] = make(map[string]bool)
		}
		byNode[node][unit] = true
	}
	for _, u := range units.Units {
		if u.Node != (ownersvc.NodeID{}) {
			add(u.ID, peer.NodeID(u.Node))
		}
	}
	for _, p := range view.Peers {
		if p.State != peer.Alive {
			continue
		}
		for unit, node := range p.Nodes {
			add(unit, node)
		}
	}
	shared := make(map[string]bool)
	for _, set := range byNode {
		if len(set) > 1 {
			for unit := range set {
				shared[unit] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(shared))
}

// logSharedNodes warns once per change of the units that share a node.
func (r *groupRuntime) logSharedNodes(shared []string) {
	report := strings.Join(shared, ", ")
	if report == r.sharedLogged {
		return
	}
	r.sharedLogged = report
	if report != "" {
		r.c.Warningf("group %s: units report into a node another unit also reports into, so one target may be "+
			"configured under several identities: %s", r.c.Name, report)
	}
}

// schedule arms the timer for the next evaluation: the end of the decision's hold-down or of the earliest local
// lease, whichever comes first. It stops the timer when neither is due.
func (r *groupRuntime) schedule(timer *time.Timer) {
	timer.Stop()
	at := r.decision.NextEvaluation
	if exp := r.units.NextExpiry; !exp.IsZero() && (at.IsZero() || exp.Before(at)) {
		at = exp
	}
	if !at.IsZero() {
		timer.Reset(max(at.Sub(r.c.now()), 0))
	}
}

// stop first tells the group's local consumers to keep their state, so they neither start nor stop collecting while
// the member leaves. Then it withdraws the group's status, so ha-takeover refuses the group while it leaves; a
// request that arrives together with the stop can still be acknowledged and dropped. With handOver it leaves the
// member's state for the group's next runtime. Then it leaves the group.
func (r *groupRuntime) stop(handOver bool) {
	c := r.c
	r.ownership.Close()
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

// unitRows returns one row per unit the local member or a visible peer has.
func (r *groupRuntime) unitRows(view peer.View) []status.UnitState {
	if len(r.decision.Units) == 0 {
		return nil
	}
	names := map[string]string{r.c.deps.Member.ID: r.c.deps.Member.Name}
	for _, p := range view.Peers {
		names[p.ID] = p.Name
	}
	member := func(id string) status.Member {
		if id == "" {
			return status.Member{}
		}
		return status.Member{ID: id, Name: names[id]}
	}
	rows := make([]status.UnitState, 0, len(r.decision.Units))
	for _, u := range r.decision.Units {
		candidates := make([]status.Member, 0, len(u.Candidates))
		for _, id := range u.Candidates {
			candidates = append(candidates, member(id))
		}
		rows = append(rows, status.UnitState{
			ID:         u.ID,
			Owner:      member(u.Owner),
			Candidates: candidates,
		})
	}
	return rows
}

func (r *groupRuntime) localState(view peer.View, shared []string) *localState {
	members := map[status.Membership]int{
		status.MembershipAlive: 1,
	}
	for _, p := range view.Peers {
		members[membership(p.State)]++
	}
	members[status.MembershipFailed] += len(view.Unreached)
	var units unitCounts
	for _, u := range r.decision.Units {
		switch u.Owner {
		case "":
			units.noOwner++
		case r.decision.Self.ID:
			units.ownedHere++
		default:
			units.ownedElsewhere++
		}
		if u.SingleCandidate() {
			units.singleCandidate++
		}
	}
	units.sharedNode = len(shared)
	return &localState{
		role:          role(r.decision.Self.State),
		epoch:         r.decision.Self.Epoch,
		members:       members,
		activeMembers: len(r.decision.ActiveMembers),
		units:         units,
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
