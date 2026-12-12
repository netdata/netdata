// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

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
