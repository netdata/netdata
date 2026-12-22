// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

type collectorMetrics struct {
	role          metrix.StateSetInstrument
	epoch         metrix.SnapshotGauge
	members       map[status.Membership]metrix.SnapshotGauge
	peerState     metrix.SnapshotStateSetVec
	activeMembers metrix.SnapshotGauge
	units         unitMetrics
}

type unitMetrics struct {
	ownedHere       metrix.SnapshotGauge
	ownedElsewhere  metrix.SnapshotGauge
	noOwner         metrix.SnapshotGauge
	noOwnerOverdue  metrix.SnapshotGauge
	singleCandidate metrix.SnapshotGauge
	sharedNode      metrix.SnapshotGauge
}

func newCollectorMetrics(m metrix.SnapshotMeter) collectorMetrics {
	states := make([]string, 0, len(status.Roles))
	for _, role := range status.Roles {
		states = append(states, string(role))
	}
	members := make(map[status.Membership]metrix.SnapshotGauge, len(status.Memberships))
	memberships := make([]string, 0, len(status.Memberships))
	for _, ms := range status.Memberships {
		members[ms] = m.Gauge("members_" + string(ms))
		memberships = append(memberships, string(ms))
	}
	return collectorMetrics{
		role: m.StateSet(
			"role_state",
			metrix.WithStateSetStates(states...),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		epoch:   m.Gauge("takeover_epoch"),
		members: members,
		peerState: m.Vec("peer").StateSet(
			"peer_state",
			metrix.WithStateSetStates(memberships...),
			metrix.WithStateSetMode(metrix.ModeEnum),
		),
		activeMembers: m.Gauge("active_members"),
		units: unitMetrics{
			ownedHere:       m.Gauge("units_owned_here"),
			ownedElsewhere:  m.Gauge("units_owned_elsewhere"),
			noOwner:         m.Gauge("units_no_owner"),
			noOwnerOverdue:  m.Gauge("units_no_owner_overdue"),
			singleCandidate: m.Gauge("units_single_candidate"),
			sharedNode:      m.Gauge("units_shared_node"),
		},
	}
}

// Collect reports the local member's role and takeover epoch, and the group's members, configured peers, active
// members and units as the local member sees them, as the running runtime holds them. Units without an owner for
// longer than a normal election are counted at the time of the collection.
func (c *Collector) Collect(context.Context) error {
	latest, ok := c.latestReport()
	if !ok {
		return errors.New("group runtime is not running")
	}
	c.metrics.role.Enable(string(latest.role))
	c.metrics.epoch.Observe(float64(latest.epoch))
	for ms, g := range c.metrics.members {
		g.Observe(float64(latest.members[ms]))
	}
	for _, p := range latest.entries {
		c.metrics.peerState.WithLabelValues(p.entry).Enable(string(p.membership))
	}
	c.metrics.activeMembers.Observe(float64(latest.activeMembers))
	u := c.metrics.units
	u.ownedHere.Observe(float64(latest.units.ownedHere))
	u.ownedElsewhere.Observe(float64(latest.units.ownedElsewhere))
	u.noOwner.Observe(float64(latest.units.noOwner))
	u.noOwnerOverdue.Observe(float64(overdueUnits(latest.noOwnerSince, c.now(), c.noOwnerBound())))
	u.singleCandidate.Observe(float64(latest.units.singleCandidate))
	u.sharedNode.Observe(float64(latest.units.sharedNode))
	return nil
}
