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

// Each configured entry gets the least available state of the members it matches, failed while it matches none; an
// entry not looked up yet and an entry naming only this member get none.
func TestPeerStates(t *testing.T) {
	view := peer.View{
		Peers: []peer.Peer{
			{ID: "m2", Name: "lab-m2", State: peer.Alive},
			{ID: "m3", Name: "lab-m3", State: peer.Failed},
			{ID: "m4", Name: "lab-m4", State: peer.Left},
		},
		ConfiguredPeers: []peer.ConfiguredPeer{
			{Entry: "lab-m2:7946", LookedUp: true, Members: []string{"m2"}},
			{Entry: "lab-m3:7946", LookedUp: true, Members: []string{"m3"}},
			{Entry: "lab-m4:7946", LookedUp: true, Members: []string{"m4"}},
			{Entry: "pollers.example:7946", LookedUp: true, Members: []string{"m2", "m4"}},
			{Entry: "192.0.2.14:7946", LookedUp: true},
			{Entry: "lab-m1:7946", LookedUp: true, Self: true},
			{Entry: "slow.example:7946"},
		},
	}
	assert.Equal(t, []entryState{
		{entry: "lab-m2:7946", membership: status.MembershipAlive},
		{entry: "lab-m3:7946", membership: status.MembershipFailed},
		{entry: "lab-m4:7946", membership: status.MembershipLeft},
		{entry: "pollers.example:7946", membership: status.MembershipLeft},
		{entry: "192.0.2.14:7946", membership: status.MembershipFailed},
	}, entryStates(view))
}

// The status view shows a configured peer that matches no known member with the name last seen at its entry and no
// member ID; an entry that matched several members, or none yet, shows no name.
func TestRememberedNames(t *testing.T) {
	r := &groupRuntime{
		c:          &Collector{},
		entryNames: make(map[string]string),
	}
	r.c.Name = testGroup
	m3 := peer.Peer{ID: "m3", Name: "lab-m3", State: peer.Alive}
	r.rememberNames(peer.View{
		Peers: []peer.Peer{m3, {ID: "m4", Name: "lab-m4", State: peer.Alive}},
		ConfiguredPeers: []peer.ConfiguredPeer{
			{Entry: "lab-m3:7946", LookedUp: true, Members: []string{"m3"}},
			{Entry: "pollers.example:7946", LookedUp: true, Members: []string{"m3", "m4"}},
		},
	})

	forgotten := peer.View{
		ConfiguredPeers: []peer.ConfiguredPeer{
			{Entry: "lab-m3:7946", LookedUp: true},
			{Entry: "pollers.example:7946", LookedUp: true},
			{Entry: "192.0.2.14:7946", LookedUp: true},
		},
	}
	r.rememberNames(forgotten)
	assert.Equal(t, []status.MemberRow{
		{Address: "192.0.2.14:7946", Membership: status.MembershipFailed},
		{Identity: status.Identity{Name: "lab-m3"}, Address: "lab-m3:7946", Membership: status.MembershipFailed},
		{Address: "pollers.example:7946", Membership: status.MembershipFailed},
	}, r.memberRows(forgotten)[1:], "after this member's own row, sorted by entry")

	// A member that comes back under another name renames its entry.
	m3.Name = "lab-m3-new"
	r.rememberNames(peer.View{
		Peers:           []peer.Peer{m3},
		ConfiguredPeers: []peer.ConfiguredPeer{{Entry: "lab-m3:7946", LookedUp: true, Members: []string{"m3"}}},
	})
	assert.Equal(t, "lab-m3-new", r.entryNames["lab-m3:7946"])

	// An entry that comes to match several members drops the name it had.
	r.rememberNames(peer.View{
		Peers:           []peer.Peer{m3, {ID: "m4", Name: "lab-m4", State: peer.Alive}},
		ConfiguredPeers: []peer.ConfiguredPeer{{Entry: "lab-m3:7946", LookedUp: true, Members: []string{"m3", "m4"}}},
	})
	assert.NotContains(t, r.entryNames, "lab-m3:7946")
}

// The chart has one instance per entry, its ID built from the entry, labeled with the entry only.
func TestPeerStateCharts(t *testing.T) {
	c := newGroup(testProc(t), testGroup)
	plan := newPeerStatePlanner(t, c).collect([]entryState{
		{entry: "lab-m2.example:7946", membership: status.MembershipFailed},
		{entry: "[2001:db8::3]:7946", membership: status.MembershipFailed},
		{entry: "192.0.2.14:7946", membership: status.MembershipAlive},
	})
	assert.Equal(t, map[string]map[string]string{
		"ha_peer_state_lab-m2_example:7946": {"peer": "lab-m2.example:7946"},
		"ha_peer_state_[2001:db8::3]:7946":  {"peer": "[2001:db8::3]:7946"},
		"ha_peer_state_192_0_2_14:7946":     {"peer": "192.0.2.14:7946"},
	}, createdPeerCharts(plan))
	assert.Equal(t, map[string]map[string]metrix.SampleValue{
		"ha_peer_state_lab-m2_example:7946": {"alive": 0, "failed": 1, "left": 0},
		"ha_peer_state_[2001:db8::3]:7946":  {"alive": 0, "failed": 1, "left": 0},
		"ha_peer_state_192_0_2_14:7946":     {"alive": 1, "failed": 0, "left": 0},
	}, updatedPeerCharts(plan))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

// An instance's labels stay the same before its peer is seen, once it is seen and after it fails: a label change
// makes the Agent reset the chart's alerts.
func TestPeerStateLabelsStayTheSame(t *testing.T) {
	r := &groupRuntime{
		entryNames: make(map[string]string),
	}
	c := newGroup(testProc(t), testGroup)
	p := newPeerStatePlanner(t, c)
	const chartID = "ha_peer_state_lab-m3:7946"
	collect := func(peers []peer.Peer, members ...string) chartengine.Plan {
		view := peer.View{
			Peers:           peers,
			ConfiguredPeers: []peer.ConfiguredPeer{{Entry: "lab-m3:7946", LookedUp: true, Members: members}},
		}
		r.rememberNames(view)
		return p.collect(entryStates(view))
	}

	plan := collect(nil)
	assert.Equal(t, map[string]map[string]string{chartID: {"peer": "lab-m3:7946"}}, createdPeerCharts(plan),
		"before the peer is seen")
	assert.Equal(t, map[string]metrix.SampleValue{"alive": 0, "failed": 1, "left": 0}, updatedPeerCharts(plan)[chartID])

	for _, step := range []struct {
		name  string
		state peer.MemberState
		want  map[string]metrix.SampleValue
	}{
		{"seen", peer.Alive, map[string]metrix.SampleValue{"alive": 1, "failed": 0, "left": 0}},
		{"failed", peer.Failed, map[string]metrix.SampleValue{"alive": 0, "failed": 1, "left": 0}},
	} {
		plan = collect([]peer.Peer{{ID: "m3", Name: "lab-m3", State: step.state}}, "m3")
		assert.Empty(t, createdPeerCharts(plan), step.name)
		assert.Empty(t, relabeledPeerCharts(plan), step.name)
		assert.Equal(t, step.want, updatedPeerCharts(plan)[chartID], step.name)
	}
	// Forgotten after it failed: the entry matches no member again.
	plan = collect(nil)
	assert.Empty(t, createdPeerCharts(plan), "forgotten")
	assert.Empty(t, relabeledPeerCharts(plan), "forgotten")
	assert.Equal(t, "lab-m3", r.entryNames["lab-m3:7946"], "the status view keeps the name")
}

// The alert text names the peer by its configured entry, the same for a peer seen before and one never seen; every
// label it references is on every instance. The Agent adds _collect_job.
func TestPeerUnreachableAlertText(t *testing.T) {
	healthConfig, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "health", "health.d", "ha.conf"))
	require.NoError(t, err)
	fields := alertFields(t, string(healthConfig), "ha_peer_unreachable")
	require.Equal(t, peerStateContext, fields["on"])

	c := newGroup(testProc(t), testGroup)
	plan := newPeerStatePlanner(t, c).collect([]entryState{
		{entry: "lab-m3:7946", membership: status.MembershipFailed},
		{entry: "192.0.2.14:7946", membership: status.MembershipFailed},
	})
	summaries := make(map[string]string)
	infos := make(map[string]string)
	for _, labels := range createdPeerCharts(plan) {
		labels["_collect_job"] = testGroup
		summaries[labels["peer"]] = expandLabels(t, fields["summary"], labels)
		infos[labels["peer"]] = expandLabels(t, fields["info"], labels)
	}
	assert.Equal(t, map[string]string{
		"lab-m3:7946":     "HA group pollers peer lab-m3:7946 unreachable",
		"192.0.2.14:7946": "HA group pollers peer 192.0.2.14:7946 unreachable",
	}, summaries)
	assert.True(t, strings.HasPrefix(infos["lab-m3:7946"], "Peer lab-m3:7946 of high availability group pollers is "+
		"unreachable, or the entry matches no member; ha-status shows the name last seen at it, if any."), infos["lab-m3:7946"])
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
func (p *peerStatePlanner) collect(states []entryState) chartengine.Plan {
	p.t.Helper()
	p.c.setReport(&report{
		role:    status.RoleActive,
		epoch:   1,
		members: map[status.Membership]int{status.MembershipAlive: 1},
		entries: states,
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
