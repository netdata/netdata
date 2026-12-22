// SPDX-License-Identifier: GPL-3.0-or-later

package statusfunc

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// publishingDeps publishes a member while the snapshot is taken, as a group
// starting concurrently with the request does.
type publishingDeps struct {
	clock *time.Time
}

func (d publishingDeps) Groups() []status.Group {
	*d.clock = d.clock.Add(time.Second)
	return []status.Group{{
		Name: "pollers",
		Members: []status.MemberRow{{
			Identity: status.Identity{
				ID:   "id",
				Name: "poller-a",
			},
			Address:    "192.0.2.10:7946",
			Local:      true,
			Membership: status.MembershipAlive,
			Role:       status.RoleActive,
			Epoch:      1,
			Since:      *d.clock,
			Status:     "listening",
		}},
	}}
}

// The members view reads the clock after the snapshot, so a member that took its role at the snapshot shows zero time
// in role, never a negative one.
func TestMembersViewRow(t *testing.T) {
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h := New(publishingDeps{clock: &clock}).(*handler)
	h.now = func() time.Time { return clock }

	resp := h.Handle(context.Background(), methodStatus, nil)
	require.Equal(t, 200, resp.Status)
	rows, ok := resp.Data.([][]any)
	require.True(t, ok)
	assert.Equal(t, [][]any{
		{"pollers/id", "pollers", "poller-a", "id", "192.0.2.10:7946", "yes", "alive", "active", uint64(1), int64(0),
			clock.UnixMilli(), "listening"},
	}, rows)
}

type unitDeps struct{}

func (unitDeps) Groups() []status.Group {
	a := status.Identity{ID: "id-a", Name: "poller-a"}
	b := status.Identity{ID: "id-b"}
	return []status.Group{{
		Name: "pollers",
		Units: []status.UnitRow{
			{ID: "manual:core", Module: "snmp", Job: "core", Owner: a, Candidates: []status.Identity{a, b}},
			{ID: "target:3f2a", Candidates: []status.Identity{b}},
		},
	}}
}

func TestUnitsView(t *testing.T) {
	h := New(unitDeps{})
	params := funcapi.ResolvedParams{paramView: {IDs: []string{viewUnits}}}

	resp := h.Handle(context.Background(), methodStatus, params)
	require.Equal(t, 200, resp.Status)
	assert.Equal(t, [][]any{
		{"pollers/manual:core", "pollers", "manual:core", "snmp", "core", "poller-a", "id-a", "poller-a, id-b", "id-a, id-b", 2},
		{"pollers/target:3f2a", "pollers", "target:3f2a", "", "", "", "", "id-b", "id-b", 1},
	}, resp.Data)

	// Without the parameter, the Function lists members.
	resp = h.Handle(context.Background(), methodStatus, nil)
	require.Equal(t, 200, resp.Status)
	assert.Equal(t, [][]any{}, resp.Data)
}

// limitDeps is one group at the unit limit, 10,000 units, each with three candidates and a local job.
type limitDeps struct{ groups []status.Group }

func newLimitDeps() limitDeps {
	members := []status.Identity{
		{ID: "8f6c1d2e-0a4b-4c3d-9e8f-7a6b5c4d3e2f", Name: "poller-a.example.internal"},
		{ID: "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d", Name: "poller-b.example.internal"},
		{ID: "9f8e7d6c-5b4a-4392-8170-6f5e4d3c2b1a", Name: "poller-c.example.internal"},
	}
	units := make([]status.UnitRow, 10000)
	for i := range units {
		units[i] = status.UnitRow{
			ID:         fmt.Sprintf("target:%032x", i),
			Module:     "snmp",
			Job:        fmt.Sprintf("switch-%05d", i),
			Owner:      members[i%3],
			Candidates: members,
		}
	}
	return limitDeps{groups: []status.Group{{Name: "pollers", Units: units}}}
}

func (d limitDeps) Groups() []status.Group { return d.groups }

// BenchmarkUnitsViewAtTheUnitLimit builds and encodes the units view of a group at the unit limit; it reports the
// size of the encoded response.
func BenchmarkUnitsViewAtTheUnitLimit(b *testing.B) {
	h := New(newLimitDeps())
	params := funcapi.ResolvedParams{paramView: {IDs: []string{viewUnits}}}
	var size int
	for b.Loop() {
		resp := h.Handle(context.Background(), methodStatus, params)
		data, err := json.Marshal(resp)
		if err != nil {
			b.Fatal(err)
		}
		size = len(data)
	}
	b.ReportMetric(float64(size), "response-bytes")
}

type unmatchedPeerDeps struct{}

func (unmatchedPeerDeps) Groups() []status.Group {
	return []status.Group{{
		Name: "pollers",
		Members: []status.MemberRow{{
			Identity: status.Identity{
				Name: "lab-m3",
			},
			Address:    "lab-m3:7946",
			Membership: status.MembershipFailed,
		}},
	}}
}

// A configured peer that matches no known member is keyed by its entry and shows the last name seen there, with no ID,
// epoch or time in role.
func TestUnmatchedPeerRow(t *testing.T) {
	resp := New(unmatchedPeerDeps{}).Handle(context.Background(), methodStatus, nil)
	require.Equal(t, 200, resp.Status)
	rows, ok := resp.Data.([][]any)
	require.True(t, ok)
	require.Len(t, rows, 1)
	assert.Equal(t, []any{
		"pollers/lab-m3:7946", "pollers", "lab-m3", "", "lab-m3:7946", "no", "failed", "", nil, nil, nil, "",
	}, rows[0])
}
