// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"maps"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testNodeA = "22222222-2222-2222-2222-222222222222"
	testNodeB = "33333333-3333-3333-3333-333333333333"
	testNodeC = "44444444-4444-4444-4444-444444444444"
)

func TestVnodeOwnershipOf(t *testing.T) {
	tests := map[string]struct {
		snapshot jobruntime.VnodeSnapshot
		want     vnodeOwnership
	}{
		"no vnode": {
			want: vnodeOwnership{},
		},
		"unshared": {
			snapshot: jobruntime.VnodeSnapshot{
				Vnode: &vnodes.VirtualNode{
					Name: "db",
					GUID: testNodeA,
				},
			},
			want: vnodeOwnership{
				node: testNodeA,
			},
		},
		"unshared without a valid GUID": {
			snapshot: jobruntime.VnodeSnapshot{
				Vnode: &vnodes.VirtualNode{
					Name: "db",
					GUID: "not-a-guid",
				},
			},
			want: vnodeOwnership{},
		},
		"shared by manual name": {
			snapshot: jobruntime.VnodeSnapshot{
				Vnode: &vnodes.VirtualNode{
					Name: "db",
					GUID: testNodeA,
				},
				HA: &ownershipunit.Option{
					Name:  "unit-a",
					Group: "g1",
				},
			},
			want: vnodeOwnership{
				nodeSharing: nodeSharing{
					shared: true,
					unit:   ownershipunit.TypeManual + ":unit-a",
					group:  "g1",
				},
				node: testNodeA,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, vnodeOwnershipOf(test.snapshot))
		})
	}
}

func TestVnodeOwnershipRebuilds(t *testing.T) {
	unshared := func(node string) vnodeOwnership {
		return vnodeOwnership{
			node: node,
		}
	}
	shared := func(unit, node string) vnodeOwnership {
		return vnodeOwnership{
			nodeSharing: nodeSharing{
				shared: true,
				unit:   unit,
			},
			node: node,
		}
	}
	tests := map[string]struct {
		built, now vnodeOwnership
		want       bool
	}{
		"unshared GUID edit keeps the live path": {
			built: unshared(testNodeA),
			now:   unshared(testNodeB),
			want:  false,
		},
		"becomes shared": {
			built: unshared(testNodeA),
			now:   shared("manual:a", testNodeA),
			want:  true,
		},
		"becomes unshared": {
			built: shared("manual:a", testNodeA),
			now:   unshared(testNodeA),
			want:  true,
		},
		"shared unchanged": {
			built: shared("manual:a", testNodeA),
			now:   shared("manual:a", testNodeA),
			want:  false,
		},
		"shared unit changed": {
			built: shared("manual:a", testNodeA),
			now:   shared("manual:b", testNodeA),
			want:  true,
		},
		"shared GUID changed": {
			built: shared("manual:a", testNodeA),
			now:   shared("manual:a", testNodeB),
			want:  true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, test.built.rebuilds(test.now))
		})
	}
}

func TestNodeIndexConflict(t *testing.T) {
	sharedA := nodeSharing{
		shared: true,
		unit:   "manual:a",
	}
	sharedB := nodeSharing{
		shared: true,
		unit:   "manual:b",
	}
	declared := func(label, node string, sharing nodeSharing) *nodeHolding {
		return &nodeHolding{
			label:   label,
			node:    node,
			sharing: sharing,
		}
	}
	onVnode := func(label, vnode, node string) *nodeHolding {
		return &nodeHolding{
			label: label,
			vnode: vnode,
			pin: vnodeOwnership{
				node: node,
			},
		}
	}
	tests := map[string]struct {
		holdings map[string]*nodeHolding
		vnodes   map[string]vnodeOwnership // current vnode ownership
		id       string
		node     string
		sharing  nodeSharing
		skip     string
		want     string
	}{
		"same unit": {
			holdings: map[string]*nodeHolding{
				"m_x": declared("m:x", testNodeA, sharedA),
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedA,
			want:    "",
		},
		"different unit names the smallest label": {
			holdings: map[string]*nodeHolding{
				"m_x": declared("m:x", testNodeA, sharedA),
				"m_w": declared("m:w", testNodeA, sharedA),
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedB,
			want:    "m:w",
		},
		"other node": {
			holdings: map[string]*nodeHolding{
				"m_x": declared("m:x", testNodeB, sharedA),
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedB,
			want:    "",
		},
		"own holding is ignored": {
			holdings: map[string]*nodeHolding{
				"m_y": declared("m:y", testNodeA, sharedA),
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedB,
			want:    "",
		},
		"unknown node is not checked": {
			holdings: map[string]*nodeHolding{
				"m_x": declared("m:x", testNodeA, sharedA),
			},
			id:      "m_y",
			sharing: sharedB,
			want:    "",
		},
		"vnode holder is compared with the vnode's current sharing": {
			holdings: map[string]*nodeHolding{
				"m_x": onVnode("m:x", "db", testNodeA),
			},
			vnodes: map[string]vnodeOwnership{
				"db": {
					nodeSharing: sharedA,
					node:        testNodeA,
				},
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedA,
			want:    "",
		},
		"unshared vnode holder conflicts with a shared job": {
			holdings: map[string]*nodeHolding{
				"m_x": onVnode("m:x", "db", testNodeA),
			},
			vnodes: map[string]vnodeOwnership{
				"db": {
					node: testNodeA,
				},
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedA,
			want:    "m:x",
		},
		"vnode holder whose vnode moved to another node": {
			holdings: map[string]*nodeHolding{
				"m_x": onVnode("m:x", "db", testNodeA),
			},
			vnodes: map[string]vnodeOwnership{
				"db": {
					node: testNodeB,
				},
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedA,
			want:    "",
		},
		"vnode holder whose vnode moved onto the node": {
			holdings: map[string]*nodeHolding{
				"m_x": onVnode("m:x", "db", testNodeB),
			},
			vnodes: map[string]vnodeOwnership{
				"db": {
					node: testNodeA,
				},
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedA,
			want:    "m:x",
		},
		"jobs of the skipped vnode are not compared": {
			holdings: map[string]*nodeHolding{
				"m_x": onVnode("m:x", "db", testNodeA),
			},
			vnodes: map[string]vnodeOwnership{
				"db": {
					node: testNodeA,
				},
			},
			id:      "m_y",
			node:    testNodeA,
			sharing: sharedA,
			skip:    "db",
			want:    "",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			index := newNodeIndex()
			for id, h := range test.holdings {
				index.set(id, h, test.vnodes[h.vnode])
			}
			assert.Equal(t, test.want, index.conflict(test.id, test.node, test.sharing, test.skip))
		})
	}
}

func TestNodeIndexSetWakesWaitingJobs(t *testing.T) {
	holding := func(unit string) *nodeHolding {
		return &nodeHolding{
			label: "m:x",
			node:  testNodeA,
			sharing: nodeSharing{
				shared: true,
				unit:   unit,
			},
		}
	}
	tests := map[string]struct {
		before *nodeHolding
		after  *nodeHolding
		want   []string
	}{
		"add": {
			after: holding("manual:a"),
		},
		"equal holding": {
			before: holding("manual:a"),
			after:  holding("manual:a"),
		},
		"change": {
			before: holding("manual:a"),
			after:  holding("manual:b"),
			want:   []string{"m_w"},
		},
		"removal": {
			before: holding("manual:a"),
			want:   []string{"m_w"},
		},
		"removal of no holding": {},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			index := newNodeIndex()
			if test.before != nil {
				index.set("m_x", test.before, vnodeOwnership{})
			}
			index.refuse("m_w")
			assert.Equal(t, test.want, index.set("m_x", test.after, vnodeOwnership{}))
			assert.Equal(t, []string{"m_w"}, index.waiters(), "a woken job waits until it commits again")
			got, ok := index.holding("m_x")
			assert.Equal(t, test.after != nil, ok)
			if test.after != nil {
				assert.Equal(t, *test.after, got)
				assert.Equal(t, map[string]map[string]struct{}{testNodeA: {"m_x": {}}}, index.byNode)
			} else {
				assert.Empty(t, index.byNode)
			}
		})
	}
}

func TestNodeIndexRefuse(t *testing.T) {
	holding := &nodeHolding{
		label: "m:x",
		node:  testNodeA,
		sharing: nodeSharing{
			shared: true,
			unit:   "manual:a",
		},
	}
	tests := map[string]struct {
		held bool
		want []string
	}{
		"held node is released and wakes the others": {
			held: true,
			want: []string{"m_w"},
		},
		"no holding wakes nobody": {
			held: false,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			index := newNodeIndex()
			if test.held {
				index.set("m_x", holding, vnodeOwnership{})
			}
			index.refuse("m_w")
			assert.Equal(t, test.want, index.refuse("m_x"))
			_, held := index.holding("m_x")
			assert.False(t, held)
			assert.Empty(t, index.byNode)
			assert.Equal(t, []string{"m_w", "m_x"}, index.waiters())

			index.unwait("m_x")
			assert.Equal(t, []string{"m_w"}, index.waiters(), "a job leaves with its refusal")
		})
	}
}

func TestNodeIndexTracksVnodes(t *testing.T) {
	sharedA := nodeSharing{
		shared: true,
		unit:   "manual:a",
	}
	onA := vnodeOwnership{
		node: testNodeA,
	}
	onB := vnodeOwnership{
		node: testNodeB,
	}
	holding := func(id string) *nodeHolding {
		return &nodeHolding{
			label: "m:" + id,
			vnode: "db",
		}
	}
	index := newNodeIndex()

	// The first job of a vnode tracks it with the ownership it is given;
	// later jobs keep the tracked value.
	index.set("m_x", holding("x"), onA)
	index.set("m_y", holding("y"), onB)
	now, tracked := index.vnode("db")
	assert.True(t, tracked)
	assert.Equal(t, onA, now)
	assert.Equal(t, "m:x", index.conflict("m_z", testNodeA, sharedA, ""))
	assert.Empty(t, index.conflict("m_z", testNodeB, sharedA, ""))

	// A committed edit moves the vnode's jobs to the new node.
	index.rekey("db", onB)
	assert.Empty(t, index.conflict("m_z", testNodeA, sharedA, ""))
	assert.Equal(t, "m:x", index.conflict("m_z", testNodeB, sharedA, ""))

	// A job that holds the vnode again keeps the tracked value.
	index.set("m_x", holding("x"), onA)
	now, _ = index.vnode("db")
	assert.Equal(t, onB, now)

	// An untracked vnode is not re-keyed; the last job's leaving untracks it.
	index.rekey("other", onA)
	index.set("m_x", nil, vnodeOwnership{})
	index.refuse("m_y")
	_, tracked = index.vnode("db")
	assert.False(t, tracked)
	assert.Empty(t, index.vnodes)
	assert.Empty(t, index.vnodesByNode)
	assert.Empty(t, index.byVnode)
}

// The epoch counts the writes that change what an ownership decision reads:
// a write that leaves the index as it was does not refuse the commits that
// read it.
func TestNodeIndexEpochCountsChanges(t *testing.T) {
	held := func(vnode string) *nodeHolding {
		return &nodeHolding{
			label: "m:a",
			vnode: vnode,
		}
	}
	tests := map[string]struct {
		prior *nodeHolding
		write func(*nodeIndex)
		moves bool
	}{
		"first holding":   {write: func(ni *nodeIndex) { ni.set("m_a", held("db"), vnodeOwnership{}) }, moves: true},
		"equal holding":   {prior: held("db"), write: func(ni *nodeIndex) { ni.set("m_a", held("db"), vnodeOwnership{}) }},
		"other holding":   {prior: held("db"), write: func(ni *nodeIndex) { ni.set("m_a", held("other"), vnodeOwnership{}) }, moves: true},
		"dropped":         {prior: held("db"), write: func(ni *nodeIndex) { ni.set("m_a", nil, vnodeOwnership{}) }, moves: true},
		"nothing dropped": {write: func(ni *nodeIndex) { ni.set("m_a", nil, vnodeOwnership{}) }},
		"refused holder":  {prior: held("db"), write: func(ni *nodeIndex) { ni.refuse("m_a") }, moves: true},
		"refused, none":   {write: func(ni *nodeIndex) { ni.refuse("m_a") }},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			index := newNodeIndex()
			if tc.prior != nil {
				index.set("m_a", tc.prior, vnodeOwnership{})
			}
			before := index.epoch.Load()
			tc.write(index)
			assert.Equal(t, tc.moves, index.epoch.Load() != before)
		})
	}
}

// A vnode job reshared by a vnode commit still writes the ownership it last
// followed until its rebuild commits; the index keeps it there, and a commit
// that makes it current again forgets it.
func TestNodeIndexKeepsReshareJobAtOldOwnership(t *testing.T) {
	shared := func(unit, node string) vnodeOwnership {
		return vnodeOwnership{
			nodeSharing: nodeSharing{
				shared: true,
				unit:   unit,
			},
			node: node,
		}
	}
	unshared := func(node string) vnodeOwnership {
		return vnodeOwnership{
			node: node,
		}
	}
	tests := map[string]struct {
		pin   vnodeOwnership
		edits []vnodeOwnership
		want  map[string]vnodeOwnership // job ID → the old ownership it is kept at
	}{
		"moved to another node": {
			pin:   shared("manual:old", testNodeA),
			edits: []vnodeOwnership{shared("manual:old", testNodeB)},
			want:  map[string]vnodeOwnership{"m_x": shared("manual:old", testNodeA)},
		},
		"sharing changed on the same node": {
			pin:   shared("manual:old", testNodeA),
			edits: []vnodeOwnership{shared("manual:new", testNodeA)},
			want:  map[string]vnodeOwnership{"m_x": shared("manual:old", testNodeA)},
		},
		"edited back": {
			pin:   shared("manual:old", testNodeA),
			edits: []vnodeOwnership{shared("manual:old", testNodeB), shared("manual:old", testNodeA)},
			want:  map[string]vnodeOwnership{},
		},
		"a second edit keeps the first old ownership": {
			pin:   shared("manual:old", testNodeA),
			edits: []vnodeOwnership{shared("manual:old", testNodeB), shared("manual:new", testNodeC)},
			want:  map[string]vnodeOwnership{"m_x": shared("manual:old", testNodeA)},
		},
		"unshared job keeps the node it followed live": {
			pin:   unshared(testNodeA),
			edits: []vnodeOwnership{unshared(testNodeB), shared("manual:new", testNodeC)},
			want:  map[string]vnodeOwnership{"m_x": unshared(testNodeB)},
		},
		"unshared on both sides follows every edit": {
			pin:   unshared(testNodeA),
			edits: []vnodeOwnership{unshared(testNodeB), unshared(testNodeC)},
			want:  map[string]vnodeOwnership{},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			index := newNodeIndex()
			index.set("m_x", &nodeHolding{
				label: "m:x",
				vnode: "db",
				pin:   tc.pin,
			}, tc.pin)
			for _, edit := range tc.edits {
				index.rekey("db", edit)
			}
			stale := map[string]vnodeOwnership{}
			maps.Copy(stale, index.stale)
			assert.Equal(t, tc.want, stale)
			assert.Empty(t, index.mismatch())
			other := nodeSharing{
				shared: true,
				unit:   "manual:other",
			}
			for _, old := range tc.want {
				assert.Equal(t, "m:x", index.conflict("m_z", old.node, other, ""))
			}
		})
	}
}

// Jobs of one vnode rebuild at different times: a rebuilt job is not
// refused for its siblings that still write the old ownership, and a job's
// old ownership goes with its holding.
func TestNodeIndexReshareSiblings(t *testing.T) {
	old := vnodeOwnership{
		nodeSharing: nodeSharing{
			shared: true,
			unit:   "manual:old",
		},
		node: testNodeA,
	}
	next := vnodeOwnership{
		nodeSharing: nodeSharing{
			shared: true,
			unit:   "manual:new",
		},
		node: testNodeA,
	}
	holding := func(id string, pin vnodeOwnership) *nodeHolding {
		return &nodeHolding{
			label: "m:" + id,
			vnode: "db",
			pin:   pin,
		}
	}
	index := newNodeIndex()
	index.set("m_x", holding("x", old), old)
	index.set("m_y", holding("y", old), old)
	index.rekey("db", next)
	require.Len(t, index.stale, 2)

	// y rebuilds first: its siblings do not refuse it, other jobs of either
	// sharing are refused.
	assert.Empty(t, index.conflict("m_y", next.node, next.nodeSharing, "db"))
	index.set("m_y", holding("y", next), next)
	assert.Equal(t, map[string]vnodeOwnership{"m_x": old}, index.stale)
	assert.Equal(t, "m:x", index.conflict("m_z", testNodeA, next.nodeSharing, ""))
	assert.Equal(t, "m:x", index.conflict("m_z", testNodeA, old.nodeSharing, ""))
	assert.Empty(t, index.mismatch())

	// x's claim turns dormant: the old ownership is gone with its holding.
	index.set("m_x", nil, vnodeOwnership{})
	assert.Empty(t, index.stale)
	assert.Empty(t, index.staleByNode)
	assert.Empty(t, index.conflict("m_z", testNodeA, next.nodeSharing, ""))
	assert.Empty(t, index.mismatch())

	// A refusal drops it too.
	index.rekey("db", old)
	require.Len(t, index.stale, 1)
	index.refuse("m_y")
	assert.Empty(t, index.stale)
	assert.Empty(t, index.staleByNode)
}
