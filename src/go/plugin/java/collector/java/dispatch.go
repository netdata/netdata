// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// maxProducers bounds the JVMs on one host that are or may be instrumented.
const maxProducers = 6

// dispatch returns a request for at most one candidate, after persisting its
// uncertain outcome. Only then may the helper contact the JVM.
func (c *Collector) dispatch(
	ctx context.Context,
	j *journal,
	pending []protocol.Process,
) (*protocol.AttachRequest, error) {
	producers := 0
	for _, a := range j.state.Attempts {
		if a.mayBeLoaded() {
			producers++
		}
	}
	for _, p := range pending {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, exists := j.state.Attempts[p.Instance()]; p.PriorLoad || exists {
			continue
		}
		if producers >= maxProducers || len(j.state.Attempts) >= maxAttempts {
			c.setTarget(targetState{
				Process: p,
				Status:  statusDeferred,
				Detail:  detailDeferred,
			})
			continue
		}
		if !c.allows(p.UID) {
			continue
		}
		return c.beginAttempt(j, p)
	}
	return nil, nil
}

func (c *Collector) beginAttempt(j *journal, p protocol.Process) (*protocol.AttachRequest, error) {
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	a := attempt{
		Process: p,
		Token:   token,
		Status:  protocol.Unknown,
		Detail:  detailUnconfirmed,
	}
	j.state.Attempts[p.Instance()] = a
	if err := j.save(); err != nil {
		return nil, err
	}
	c.admit(a)
	c.setTarget(targetState{
		Process:     p,
		Status:      statusAttaching,
		Detail:      a.Detail,
		MayBeLoaded: true,
	})
	return &protocol.AttachRequest{
		Version:     protocol.Version,
		PID:         p.PID,
		UID:         p.UID,
		GID:         p.GID,
		StartTime:   p.StartTime,
		BootID:      p.BootID,
		Application: p.Application,
		Token:       a.Token,
		Port:        j.state.Port,
		Certificate: j.state.Receiver.Certificate,
	}, nil
}

func (c *Collector) acknowledge(j *journal, instance string, outcome protocol.AttachResult) error {
	a := j.state.Attempts[instance]
	a.Status, a.Detail = outcome.Status, outcome.Detail
	if !a.mayBeLoaded() {
		c.revoke(instance)
	}
	j.state.Attempts[instance] = a
	c.settleTarget(instance, a)
	return j.save()
}
