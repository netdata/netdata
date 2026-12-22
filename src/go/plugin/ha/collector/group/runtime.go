// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"fmt"
	"time"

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
	if c.peerCfg != nil {
		if err := c.proc.listeners.Claim(c.peerCfg.Listen, c.Name); err != nil {
			return err
		}
		defer c.proc.listeners.Release(c.peerCfg.Listen, c.Name)
	}
	persisted, err := loadState(c.deps.StateDir, c.Name)
	if err != nil {
		return err
	}
	core, kept, err := c.newCore(persisted)
	if err != nil {
		return err
	}
	r := &groupRuntime{
		c:         c,
		core:      core,
		persisted: persisted,
		controlCh: make(chan controlRequest),
		stopped:   make(chan struct{}),
		unitsCh:   make(chan struct{}, 1),
		// A new runtime counts from its own first decision, even when it continues its predecessor's role.
		noOwnerSince:   make(map[string]time.Time),
		entryNames:     make(map[string]string),
		role:           kept.role,
		roleSince:      kept.roleSince,
		listenerStatus: statusNoListener,
	}
	if c.peerCfg == nil && !persisted.ForcedStandby {
		// A group of one has nobody to wait for.
		core.Promote()
	}
	if c.peerCfg != nil {
		cfg := *c.peerCfg
		if c.newTransport != nil {
			cfg.NewTransport = c.newTransport(cfg.Listen)
		}
		if r.membership, err = peer.New(cfg); err != nil {
			return err
		}
	}
	// Every return releases the control requests that wait for this runtime.
	defer close(r.stopped)
	defer c.setReport(nil)
	r.ownership = c.deps.Ownership.Register(c.Name, r.unitsChanged)
	defer r.ownership.Close()

	snapshot, err := r.decide()
	if err != nil {
		return err
	}
	retry := r.startNetwork()
	if r.membership != nil {
		// Include the listener status and the advertised address in the initial snapshot.
		if snapshot, err = r.decide(); err != nil {
			r.stop(false)
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		r.stop(true)
		return err
	}
	// Other groups may already serve requests. Expose the rows and control hook together at readiness.
	r.publication = c.deps.Registry.Publish(snapshot, r.control)
	defer r.publication.Close()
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

// newCore continues the member's decision state left by the group's previous runtime in this process, or starts
// pending. It also returns what that runtime left when its role continues, so the reported role keeps its start time;
// empty otherwise. The persisted state decides the forced standby, whatever the previous runtime left.
func (c *Collector) newCore(persisted persistedState) (*decision.Core, carryOver, error) {
	// A peer's unit list normally arrives within one exchange, which the failure timeout bounds per send.
	cfg := decision.Config{
		Self:         c.deps.Member.ID,
		HoldDown:     c.HoldDown.Duration(),
		UnitListWait: c.FailureTimeout.Duration(),
	}
	now := c.now()
	var (
		core *decision.Core
		kept carryOver
		err  error
	)
	// A snapshot whose epoch is not the persisted one is not this member's latest state.
	co, ok := c.proc.carryOvers.Take(c.Name, c.deps.Member.ID)
	if ok && co.snapshot.Epoch() == persisted.TakeoverEpoch {
		var continued bool
		core, continued, err = decision.FromSnapshot(cfg, co.snapshot, now)
		if continued {
			kept = co
		}
	} else {
		core, err = decision.New(cfg, persisted.TakeoverEpoch, now)
	}
	if err != nil {
		return nil, carryOver{}, err
	}
	if persisted.ForcedStandby {
		core.Hold()
	} else {
		core.Resume()
	}
	return core, kept, nil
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

	// persisted is the group's state as the state file holds it. The core's forced standby always equals its hold.
	persisted persistedState
	decision  decision.Decision
	// units is the local unit list the decision was made with.
	units ownersvc.Units
	// sharedLogged is the shared-node report last logged, so it is logged once per change.
	sharedLogged string
	// noOwnerSince is since when each unit without an owner has had none in this runtime's decisions.
	noOwnerSince map[string]time.Time
	// entryNames is the last known name of the member of each configured peer entry, kept while the runtime runs.
	entryNames map[string]string
	// role is the role reported since roleSince; a continued runtime starts with its predecessor's.
	role           decision.Role
	roleSince      time.Time
	listenerStatus string
}

// unitsChanged asks for an evaluation because the local unit list changed.
func (r *groupRuntime) unitsChanged() {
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
		r.listenerStatus = fmt.Sprintf("listener error: %v", err)
		// The error holds the bind address, which may come from a secret reference: ha-status shows it.
		c.Limit("ha-group-listener:"+c.Name, 1, time.Minute).Warning(
			publicLine("group %s: cannot open the peer listener; ha-status shows the error", c.Name))
		return time.After(c.FailureTimeout.Duration())
	}
	r.listenerStatus = statusListening
	c.Info(publicLine("group %s: listening for peers", c.Name))
	return nil
}

// schedule arms the timer for the next evaluation: the end of the decision's hold-down or unit list wait, or of the
// earliest local lease, whichever comes first. It stops the timer when neither is due.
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
// a request already waiting is answered that the group stopped. With keepCarryOver it leaves the member's decision
// state for the group's next runtime. Then it leaves the group.
func (r *groupRuntime) stop(keepCarryOver bool) {
	c := r.c
	r.ownership.Close()
	if r.publication != nil {
		r.publication.Close()
	}
	if keepCarryOver {
		c.proc.carryOvers.Put(c.Name, c.deps.Member.ID, carryOver{
			snapshot:  r.core.Snapshot(c.now()),
			role:      r.role,
			roleSince: r.roleSince,
		})
	}
	if r.membership != nil {
		r.membership.Stop(true)
	}
}
