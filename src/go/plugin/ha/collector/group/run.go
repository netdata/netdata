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
	// noOwnerSince holds, for every unit without an owner in the latest decision, since when it has had none.
	noOwnerSince []time.Time
	peers        []peerState
}

// peerState is the state of a configured peer entry as the local member sees it.
type peerState struct {
	entry      string
	membership status.Membership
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
// the member takes the active role at once unless it is held in forced standby. The units are those the local
// consumers hold leases on in the ownership service; every decision is published there as the answers to the
// consumers. A takeover epoch is durable before it is advertised, reported or answered; a saved forced standby is
// applied before the first decision, and the first decision is made before the group is reported ready. Operator
// requests are served between decisions. Run returns early only on a setup failure (the listen port used by another
// group, listen or peer settings that do not validate), when the group's state cannot be trusted or when a takeover
// cannot be written; a network failure never ends it.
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
	saved, err := loadState(c.deps.StateDir, c.Name)
	if err != nil {
		return err
	}
	core, resumed, err := c.newCore(saved)
	if err != nil {
		return err
	}
	r := &groupRuntime{
		c:         c,
		core:      core,
		saved:     saved,
		controlCh: make(chan controlRequest),
		stopped:   make(chan struct{}),
		unitsCh:   make(chan struct{}, 1),
		// A new runtime counts from its own first decision, even when it resumes its predecessor's role.
		noOwnerSince: make(map[string]time.Time),
		names:        make(map[string]string),
		role:         resumed.role,
		roleSince:    resumed.roleSince,
		status:       statusNoListener,
	}
	if c.network == nil && !saved.ForcedStandby {
		// A group of one has nobody to wait for.
		core.Promote()
	}
	if c.network != nil {
		cfg := *c.network
		if c.newTransport != nil {
			cfg.NewTransport = c.newTransport(cfg.Listen)
		}
		if r.membership, err = peer.New(cfg); err != nil {
			return err
		}
	}
	r.publication = c.deps.Registry.Publish(c.Name, nil, r.control)
	defer r.publication.Close()
	// Every return releases the control requests that wait for this runtime.
	defer close(r.stopped)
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
		case req := <-r.controlCh:
			reply, err := r.applyControl(req.action)
			req.reply <- reply
			if err != nil {
				r.stop(false)
				return err
			}
			r.schedule(timer)
			continue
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
// otherwise. The saved state decides the forced standby, whatever the previous runtime left.
func (c *Collector) newCore(saved groupState) (*decision.Core, handoff, error) {
	core, ho, err := c.resumeOrNew(saved.TakeoverEpoch)
	if err != nil {
		return nil, handoff{}, err
	}
	if saved.ForcedStandby {
		core.Hold()
	} else {
		core.Release()
	}
	return core, ho, nil
}

func (c *Collector) resumeOrNew(epoch uint64) (*decision.Core, handoff, error) {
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
	// controlCh carries the operator requests; stopped is closed when Run returns.
	controlCh chan controlRequest
	stopped   chan struct{}
	unitsCh   chan struct{}

	// saved is the group's state as the state file holds it. The core's forced standby always equals its hold.
	saved    groupState
	decision decision.Decision
	// units is the local unit list the decision was made with.
	units ownersvc.Units
	// sharedLogged is the shared-node report last logged, so it is logged once per change.
	sharedLogged string
	// noOwnerSince is since when each unit without an owner has had none in this runtime's decisions.
	noOwnerSince map[string]time.Time
	// names is the last known name of the member of each configured peer entry, kept while the runtime runs.
	names map[string]string
	// role is the role reported since roleSince; a resumed runtime starts with its predecessor's.
	role      decision.State
	roleSince time.Time
	status    string
}

// controlRequest is an operator request; the runtime sends exactly one reply on the buffered reply channel.
type controlRequest struct {
	action status.Action
	reply  chan controlReply
}

type controlReply struct {
	result status.ControlResult
	err    error
}

// control hands an operator request to the runtime's loop and waits for its reply. A request still waiting when the
// runtime stops is not applied.
func (r *groupRuntime) control(ctx context.Context, action status.Action) (status.ControlResult, error) {
	req := controlRequest{
		action: action,
		reply:  make(chan controlReply, 1),
	}
	select {
	case r.controlCh <- req:
	case <-r.stopped:
		return status.ControlResult{}, status.ErrStopped
	case <-ctx.Done():
		return status.ControlResult{}, ctx.Err()
	}
	select {
	case reply := <-req.reply:
		return reply.result, reply.err
	case <-r.stopped:
		// The runtime replies before it stops.
		select {
		case reply := <-req.reply:
			return reply.result, reply.err
		default:
			return status.ControlResult{}, status.ErrStopped
		}
	case <-ctx.Done():
		return status.ControlResult{}, ctx.Err()
	}
}

// applyControl applies an operator request and makes the decision that follows. A hold or its end is saved before it
// is applied; a takeover is saved by the evaluation, which also ends a hold. The reply carries the request's own
// failure; the returned error is a failure that ends the runtime.
func (r *groupRuntime) applyControl(action status.Action) (controlReply, error) {
	var result string
	switch action {
	case status.ActionStandby, status.ActionResume:
		hold := action == status.ActionStandby
		switch {
		case hold && r.core.Held():
			return r.reply("already in forced standby"), nil
		case !hold && !r.core.Held():
			return r.reply("not in forced standby"), nil
		}
		note, err := r.save(groupState{TakeoverEpoch: r.saved.TakeoverEpoch, ForcedStandby: hold})
		if err != nil {
			return controlReply{err: err}, nil
		}
		if hold {
			r.core.Hold()
		} else {
			r.core.Release()
		}
		if err := r.evaluate(); err != nil {
			return controlReply{err: err}, err
		}
		result = "forced standby"
		if !hold {
			result = "resumed: " + string(role(r.decision.Self.State))
		}
		if note != "" {
			result += "; " + note
		}
	case status.ActionTakeover:
		if r.decision.Self.State == decision.StateActive {
			return r.reply("already active"), nil
		}
		held := r.core.Held()
		r.core.Promote()
		if err := r.evaluate(); err != nil {
			if held {
				err = fmt.Errorf("%w; the forced standby may have ended", err)
			}
			return controlReply{err: err}, err
		}
		result = "active"
		if held {
			result += ", forced standby ended"
		}
	default:
		return controlReply{err: fmt.Errorf("unknown action %d", action)}, nil
	}
	reply := r.reply(result)
	reply.result.Changed = true
	return reply, nil
}

func (r *groupRuntime) reply(result string) controlReply {
	return controlReply{result: status.ControlResult{
		Role:   role(r.decision.Self.State),
		Epoch:  r.decision.Self.Epoch,
		Result: result,
	}}
}

// save writes next as the group's state. An error means the file kept its state and nothing changed. When the file
// holds next but the directory sync failed, next is in force, as the file holds it, and the returned note says the
// save is not confirmed durable.
func (r *groupRuntime) save(next groupState) (note string, err error) {
	c := r.c
	replaced, err := storeState(c.deps.StateDir, c.Name, r.saved, next, c.syncDir)
	if !replaced {
		return "", err
	}
	r.saved = next
	if err != nil {
		c.Warningf("group %s: %v", c.Name, err)
		return fmt.Sprintf("saved, but the save is not confirmed durable: %v", err), nil
	}
	return "", nil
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
		// The error holds the bind address, which may come from a secret reference: ha-status shows it.
		c.Limit("ha-group-listener:"+c.Name, 1, time.Minute).Warning(
			publicLine("group %s: cannot open the peer listener; ha-status shows the error", c.Name))
		return time.After(c.FailureTimeout.Duration())
	}
	r.status = statusListening
	c.Info(publicLine("group %s: listening for peers", c.Name))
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
		// A takeover never happens in forced standby, and a promotion ends it: the new state holds no hold.
		next := groupState{TakeoverEpoch: d.Self.Epoch}
		if next.TakeoverEpoch <= r.saved.TakeoverEpoch {
			return fmt.Errorf("group state %s: takeover epoch is exhausted", statePath(c.deps.StateDir, c.Name))
		}
		if _, err := storeState(c.deps.StateDir, c.Name, r.saved, next, c.syncDir); err != nil {
			return err
		}
		r.saved = next
	}
	if r.membership != nil {
		// A member in forced standby advertises no units, so no nodes either.
		var nodes map[string]peer.NodeID
		if d.Self.State != decision.StateForcedStandby {
			nodes = unitNodes(units)
		}
		if err := r.membership.Advertise(d.Self, nodes); err != nil {
			// The encoding errors hold fixed text and counts only, no configured value.
			c.Limit("ha-group-advertise:"+c.Name, 1, time.Minute).Warning(
				publicLine("group %s: advertise: %v", c.Name, err))
		}
	}
	// A takeover starts a new term even when the role it replaces, carried over from a stopped runtime, was active.
	if r.roleSince.IsZero() || d.Self.State != r.role || d.PersistEpoch {
		r.role = d.Self.State
		r.roleSince = now
		// The member name is the Agent's host name; the role and the epoch are code values.
		c.Info(publicLine("group %s: member %s is %s with takeover epoch %d", c.Name, c.deps.Member.Name,
			d.Self.State, d.Self.Epoch))
	}
	r.ownership.Publish(units.Version, answers(d, units))
	r.decision = d
	r.units = units
	shared := sharedNodeUnits(units, view)
	r.logSharedNodes(shared)
	r.rememberNames(view)
	r.publication.Update(r.rows(view), r.unitRows(view))
	c.setLocal(r.localState(view, peerStates(view), shared, trackNoOwner(r.noOwnerSince, d.Units, now)))
	return nil
}

// rememberNames records the name of the member each configured peer entry matches, for the status view to show
// while the entry matches no known member. An entry that matches several members keeps no name.
func (r *groupRuntime) rememberNames(view peer.View) {
	for _, e := range view.Entries {
		if len(e.Members) > 1 {
			delete(r.names, e.Entry)
		}
		if len(e.Members) != 1 {
			continue
		}
		for _, p := range view.Peers {
			if p.ID == e.Members[0] && p.Name != "" {
				r.names[e.Entry] = p.Name
			}
		}
	}
}

// peerStates returns the state of every configured peer entry whose lookup completed, except an entry that names only
// this member: failed while it matches no known member, otherwise the least available state of the members it matches
// (failed, then left, then alive). An entry normally names one member, but it can name several, such as a host name
// of several addresses.
func peerStates(view peer.View) []peerState {
	byID := make(map[string]peer.Peer, len(view.Peers))
	for _, p := range view.Peers {
		byID[p.ID] = p
	}
	var states []peerState
	for _, e := range view.Entries {
		if !e.LookedUp || (e.Self && len(e.Members) == 0) {
			continue
		}
		ms := status.MembershipFailed
		if len(e.Members) > 0 {
			ms = status.MembershipAlive
			for _, id := range e.Members {
				if m := membership(byID[id].State); unavailability(m) > unavailability(ms) {
					ms = m
				}
			}
		}
		states = append(states, peerState{
			entry:      e.Entry,
			membership: ms,
		})
	}
	return states
}

// unavailability orders memberships from alive to failed.
func unavailability(ms status.Membership) int {
	switch ms {
	case status.MembershipAlive:
		return 0
	case status.MembershipLeft:
		return 1
	default:
		return 2
	}
}

// trackNoOwner updates since, from the units of a decision made at now, to since when each unit has had no owner:
// a unit keeps its time while it stays without an owner and loses it once it has an owner or is gone. It returns
// the times, a new slice the caller may keep.
func trackNoOwner(since map[string]time.Time, units []decision.Unit, now time.Time) []time.Time {
	seen := make(map[string]bool, len(since))
	for _, u := range units {
		if u.Owner != "" {
			continue
		}
		seen[u.ID] = true
		if _, ok := since[u.ID]; !ok {
			since[u.ID] = now
		}
	}
	maps.DeleteFunc(since, func(id string, _ time.Time) bool { return !seen[id] })
	return slices.Collect(maps.Values(since))
}

// noOwnerBound is the longest a normal election leaves a unit without an owner in this member's decisions. A member
// that is not held and sees no active member takes over by its own timer within twice the hold-down of losing sight
// of one, and from then on every unit it or a visible peer has gets an owner, except a unit only held members have.
// A held member waits for its peers instead: a peer may declare a failed active member failed later than this member
// does, by less than the failure timeout, then takes over by its own timer within twice the hold-down, and its
// takeover reaches this member with the write of its epoch and one exchange of advertisements. Twice the hold-down
// covers the peer's election; the failure timeout covers its later detection, the write and the exchange.
func (c *Collector) noOwnerBound() time.Duration {
	return 2*c.HoldDown.Duration() + c.FailureTimeout.Duration()
}

// overdueUnits counts the units that have had no owner for longer than bound at now.
func overdueUnits(noOwnerSince []time.Time, now time.Time, bound time.Duration) int {
	var n int
	for _, t := range noOwnerSince {
		if now.Sub(t) > bound {
			n++
		}
	}
	return n
}

// answers maps the decision to the answer every local consumer of a unit gets. In forced standby every local unit is
// answered STANDBY, a unit only this member has included.
func answers(d decision.Decision, units ownersvc.Units) map[string]ownership.Status {
	out := make(map[string]ownership.Status, len(units.Units))
	held := d.Self.State == decision.StateForcedStandby
	for _, lu := range units.Units {
		if held {
			out[lu.ID] = ownership.StatusStandby
			continue
		}
		if u, ok := d.Unit(lu.ID); ok {
			out[lu.ID] = answer(d.Self.ID, u.Owner)
		}
	}
	return out
}

// answer is what the local consumers of a unit are told for its owner. Without an owner, which on a member not held
// happens only while no active member is visible, they keep their current state: a member that starts claims nothing, and a restarted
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
// member and its alive peers that are not held know the units' nodes. Such units are most likely one target configured
// twice under different identities, so they are collected twice. A held peer collects nothing; its node list is skipped
// because an earlier list can arrive after the empty one it advertises.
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
		if p.State != peer.Alive || p.Advertised.State == decision.StateForcedStandby {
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
// the member leaves. Then it withdraws the group's status, so the operator Functions refuse the group while it leaves;
// a request already waiting is answered that the group stopped. With handOver it leaves the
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
	for _, entry := range view.Unreached() {
		rows = append(rows, status.MemberState{
			// The last known name only: an ID from the past may belong to another Agent now.
			Member: status.Member{
				Name: r.names[entry],
			},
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

func (r *groupRuntime) localState(view peer.View, peers []peerState, shared []string,
	noOwnerSince []time.Time) *localState {
	members := map[status.Membership]int{
		status.MembershipAlive: 1,
	}
	for _, p := range view.Peers {
		members[membership(p.State)]++
	}
	members[status.MembershipFailed] += len(view.Unreached())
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
		noOwnerSince:  noOwnerSince,
		peers:         peers,
	}
}

func role(s decision.State) status.Role {
	switch s {
	case decision.StateActive:
		return status.RoleActive
	case decision.StateStandby:
		return status.RoleStandby
	case decision.StateForcedStandby:
		return status.RoleForcedStandby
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

// publicLine returns a log line the job's log keeps as written when the job's configuration holds a secret
// reference, which otherwise replaces every line the group logs. The caller ensures the line holds no configured value
// but the group name, which is the job name and cannot hold a reference: a reference needs ':', which job names
// reject.
func publicLine(format string, args ...any) error {
	line := fmt.Sprintf(format, args...)
	return dyncfg.NewPublicError(line, errors.New(line))
}
