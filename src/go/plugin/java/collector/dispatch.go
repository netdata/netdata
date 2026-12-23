// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
)

// Only the control loop writes the journal. Dispatch at most one candidate,
// persisting uncertainty before allowing the helper to contact the JVM.
func (c *Collector) dispatch(ctx context.Context, j *journal, pending []protocol.Process) (*protocol.AttachRequest, error) {
	producers := 0
	for _, a := range j.state.Attempts {
		if a.Status != protocol.Blocked {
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
			c.setTarget(targetState{Process: p, Status: "Deferred", Detail: "Host monitoring limit reached"})
			continue
		}
		policy, err := c.policy()
		if err != nil {
			return nil, err
		}
		if !policy.Allows(p.UID) {
			continue
		}
		token, err := newToken()
		if err != nil {
			return nil, err
		}
		a := attempt{
			Process: p, Token: token, Status: protocol.Unknown,
			Detail: "Load unconfirmed. No repeat attempt until application restart.",
		}
		j.state.Attempts[p.Instance()] = a
		if err := j.save(); err != nil {
			return nil, err
		}
		c.register(a, c.ingress.Admit)
		c.setTarget(targetState{Process: p, Status: "Attaching", Detail: a.Detail, Residual: true})
		return &protocol.AttachRequest{
			Version: protocol.Version, PID: p.PID, UID: p.UID, GID: p.GID, StartTime: p.StartTime,
			BootID: p.BootID, Application: p.Application, Token: a.Token,
			Port: j.state.Port, Certificate: j.state.Receiver.Certificate,
		}, nil
	}
	return nil, nil
}

func (c *Collector) acknowledge(j *journal, key string, result protocol.AttachResult) error {
	a := j.state.Attempts[key]
	a.Status, a.Detail = result.Status, result.Detail
	if a.Status == protocol.Blocked {
		c.revoke(key)
	}
	j.state.Attempts[key] = a
	c.mu.Lock()
	if t, ok := c.targets[key]; ok {
		t.Residual = a.Status != protocol.Blocked
		if t.Status == "Attaching" {
			t.Status, t.Detail = a.Status, a.Detail
		}
		c.targets[key] = t
	}
	c.mu.Unlock()
	return j.save()
}
