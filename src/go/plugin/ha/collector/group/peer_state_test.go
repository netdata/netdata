// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const peerStateContext = "ha.peer_state"

// Each configured entry gets the state and the last known name of the members it matches; an entry not looked up
// yet and an entry naming only this member get none.
func TestPeerStates(t *testing.T) {
	r := &groupRuntime{
		names: make(map[string]string),
	}
	view := func(peers []peer.Peer, entries ...peer.Entry) peer.View {
		return peer.View{
			Peers:   peers,
			Entries: entries,
		}
	}
	m2 := peer.Peer{
		ID:    "m2",
		Name:  "lab-m2",
		State: peer.Alive,
	}
	m3 := peer.Peer{
		ID:    "m3",
		Name:  "lab-m3",
		State: peer.Failed,
	}
	m4 := peer.Peer{
		ID:    "m4",
		Name:  "lab-m4",
		State: peer.Left,
	}

	got := r.peerStates(view([]peer.Peer{m2, m3, m4},
		peer.Entry{
			Entry:    "lab-m2:7946",
			LookedUp: true,
			Members:  []string{"m2"},
		},
		peer.Entry{
			Entry:    "lab-m3:7946",
			LookedUp: true,
			Members:  []string{"m3"},
		},
		peer.Entry{
			Entry:    "lab-m4:7946",
			LookedUp: true,
			Members:  []string{"m4"},
		},
		peer.Entry{
			Entry:    "pollers.example:7946",
			LookedUp: true,
			Members:  []string{"m2", "m4"},
		},
		peer.Entry{
			Entry:    "192.0.2.14:7946",
			LookedUp: true,
		},
		peer.Entry{
			Entry:    "lab-m1:7946",
			LookedUp: true,
			Self:     true,
		},
		peer.Entry{
			Entry: "slow.example:7946",
		},
	))
	assert.Equal(t, []peerState{
		{entry: "lab-m2:7946", name: "lab-m2", membership: status.MembershipAlive},
		{entry: "lab-m3:7946", name: "lab-m3", membership: status.MembershipFailed},
		{entry: "lab-m4:7946", name: "lab-m4", membership: status.MembershipLeft},
		{entry: "pollers.example:7946", name: "lab-m2, lab-m4", membership: status.MembershipLeft},
		{entry: "192.0.2.14:7946", name: "192.0.2.14:7946", membership: status.MembershipFailed},
	}, got)

	// Once forgotten, a member's entry keeps its last name, and the status view shows it with no member ID.
	forgotten := view([]peer.Peer{m2},
		peer.Entry{
			Entry:    "lab-m2:7946",
			LookedUp: true,
			Members:  []string{"m2"},
		},
		peer.Entry{
			Entry:    "lab-m3:7946",
			LookedUp: true,
		},
	)
	assert.Equal(t, []peerState{
		{entry: "lab-m2:7946", name: "lab-m2", membership: status.MembershipAlive},
		{entry: "lab-m3:7946", name: "lab-m3", membership: status.MembershipFailed},
	}, r.peerStates(forgotten))
	r.c = &Collector{}
	r.c.Name = "pollers"
	rows := r.rows(forgotten)
	require.Len(t, rows, 3, "this member, lab-m2 and lab-m3")
	assert.Equal(t, status.MemberState{
		Member: status.Member{
			Name: "lab-m3",
		},
		Address:    "lab-m3:7946",
		Membership: status.MembershipFailed,
	}, rows[2])

	// A member that comes back under another name renames its entry.
	m3.Name, m3.State = "lab-m3-new", peer.Alive
	assert.Equal(t, []peerState{
		{entry: "lab-m3:7946", name: "lab-m3-new", membership: status.MembershipAlive},
	}, r.peerStates(view([]peer.Peer{m3},
		peer.Entry{
			Entry:    "lab-m3:7946",
			LookedUp: true,
			Members:  []string{"m3"},
		},
	)))
}

// The chart has one instance per entry, its ID built from the entry; a new name relabels the live instance.
func TestPeerStateCharts(t *testing.T) {
	c := newGroup(testDeps(t), "pollers")
	p := newPeerStatePlanner(t, c)

	states := []peerState{
		{entry: "lab-m2.example:7946", name: "lab-m2", membership: status.MembershipFailed},
		{entry: "[2001:db8::3]:7946", name: "[2001:db8::3]:7946", membership: status.MembershipFailed},
		{entry: "192.0.2.14:7946", name: "lab-m4", membership: status.MembershipAlive},
	}
	plan := p.collect(states)
	assert.Equal(t, map[string]map[string]string{
		"ha_peer_state_lab-m2_example:7946": {"peer": "lab-m2.example:7946", "peer_name": "lab-m2"},
		"ha_peer_state_[2001:db8::3]:7946":  {"peer": "[2001:db8::3]:7946", "peer_name": "[2001:db8::3]:7946"},
		"ha_peer_state_192_0_2_14:7946":     {"peer": "192.0.2.14:7946", "peer_name": "lab-m4"},
	}, createdPeerCharts(plan))
	assert.Equal(t, map[string]map[string]metrix.SampleValue{
		"ha_peer_state_lab-m2_example:7946": {"alive": 0, "failed": 1, "left": 0},
		"ha_peer_state_[2001:db8::3]:7946":  {"alive": 0, "failed": 1, "left": 0},
		"ha_peer_state_192_0_2_14:7946":     {"alive": 1, "failed": 0, "left": 0},
	}, updatedPeerCharts(plan))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	states[1].name = "lab-m3"
	plan = p.collect(states)
	assert.Empty(t, createdPeerCharts(plan), "a new name must not create another chart")
	assert.Equal(t, map[string]map[string]string{
		"ha_peer_state_[2001:db8::3]:7946": {"peer": "[2001:db8::3]:7946", "peer_name": "lab-m3"},
	}, relabeledPeerCharts(plan))
	assert.Equal(t, map[string]metrix.SampleValue{"alive": 0, "failed": 1, "left": 0},
		updatedPeerCharts(plan)["ha_peer_state_[2001:db8::3]:7946"], "the series under the old name is gone")
}

// The alert text names the peer by labels every instance carries: the last known name of a seen peer, and the entry
// itself for one never seen. The Agent adds _collect_job.
func TestPeerUnreachableAlertText(t *testing.T) {
	healthConfig, err := os.ReadFile(filepath.Join("..", "..", "config", "health.d", "ha.conf"))
	require.NoError(t, err)
	fields := alertFields(t, string(healthConfig), "ha_peer_unreachable")
	require.Equal(t, peerStateContext, fields["on"])

	c := newGroup(testDeps(t), "pollers")
	plan := newPeerStatePlanner(t, c).collect([]peerState{
		{entry: "lab-m3:7946", name: "lab-m3", membership: status.MembershipFailed},
		{entry: "192.0.2.14:7946", name: "192.0.2.14:7946", membership: status.MembershipFailed},
	})
	var summaries []string
	for _, labels := range createdPeerCharts(plan) {
		labels["_collect_job"] = "pollers"
		summaries = append(summaries, expandLabels(t, fields["summary"], labels))
		expandLabels(t, fields["info"], labels)
	}
	assert.ElementsMatch(t, []string{
		"HA group pollers peer lab-m3 unreachable",
		"HA group pollers peer 192.0.2.14:7946 unreachable",
	}, summaries)
}

// alertFields returns the lines of a health template by key.
func alertFields(t *testing.T, config, name string) map[string]string {
	t.Helper()
	fields := make(map[string]string)
	found := false
	for line := range strings.Lines(config) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			found = found && strings.TrimSpace(line) != ""
			continue
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if key == "template" {
			found = value == name
		}
		if found {
			fields[key] = value
		}
	}
	require.NotEmpty(t, fields, "template %s", name)
	return fields
}

var labelRef = regexp.MustCompile(`\$\{label:([^}]+)\}`)

// expandLabels replaces ${label:name} as health does; every label referenced must exist, or health would print the
// reference itself.
func expandLabels(t *testing.T, text string, labels map[string]string) string {
	t.Helper()
	return labelRef.ReplaceAllStringFunc(text, func(ref string) string {
		name := labelRef.FindStringSubmatch(ref)[1]
		value, ok := labels[name]
		assert.True(t, ok, "label %s is missing from the chart", name)
		return value
	})
}

type peerStatePlanner struct {
	t      *testing.T
	c      *Collector
	engine *chartengine.Engine
	source *collectorapi.ChartTemplateSource
}

func newPeerStatePlanner(t *testing.T, c *Collector) *peerStatePlanner {
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	engine, err := chartengine.New()
	require.NoError(t, err)
	return &peerStatePlanner{
		t:      t,
		c:      c,
		engine: engine,
		source: source,
	}
}

// collect collects the peer states once and returns the chart plan the engine builds from them.
func (p *peerStatePlanner) collect(states []peerState) chartengine.Plan {
	p.t.Helper()
	p.c.setLocal(&localState{
		role:    status.RoleActive,
		epoch:   1,
		members: map[status.Membership]int{status.MembershipAlive: 1},
		peers:   states,
	})
	_, err := collecttest.CollectScalarSeries(p.c)
	require.NoError(p.t, err)
	set, err := p.source.Capture()
	require.NoError(p.t, err)
	attempt, err := p.engine.PreparePlanWithOptions(
		p.c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()),
		chartengine.PlanOptions{
			TemplateSet: set,
		},
	)
	require.NoError(p.t, err)
	plan := attempt.Plan()
	require.NoError(p.t, attempt.Commit())
	return plan
}

func createdPeerCharts(plan chartengine.Plan) map[string]map[string]string {
	out := make(map[string]map[string]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Meta.Context == peerStateContext {
			out[a.ChartID] = a.Labels
		}
	}
	return out
}

func relabeledPeerCharts(plan chartengine.Plan) map[string]map[string]string {
	out := make(map[string]map[string]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartLabelsAction); ok && a.Meta.Context == peerStateContext {
			out[a.ChartID] = a.Labels
		}
	}
	return out
}

func updatedPeerCharts(plan chartengine.Plan) map[string]map[string]metrix.SampleValue {
	out := make(map[string]map[string]metrix.SampleValue)
	for _, action := range plan.Actions {
		a, ok := action.(chartengine.UpdateChartAction)
		if !ok || !strings.HasPrefix(a.ChartID, "ha_peer_state_") {
			continue
		}
		values := make(map[string]metrix.SampleValue)
		for _, v := range a.Values {
			values[v.Name] = metrix.SampleValue(v.Int64)
			if v.IsFloat {
				values[v.Name] = v.Float64
			}
		}
		out[a.ChartID] = values
	}
	return out
}
