// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
)

const (
	testNodeA = "22222222-2222-2222-2222-222222222222"
	testNodeB = "33333333-3333-3333-3333-333333333333"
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
			index.wait("m_w")
			assert.Equal(t, test.want, index.set("m_x", test.after, vnodeOwnership{}))
			if test.want != nil {
				assert.Empty(t, index.takeWaiting(), "woken jobs are forgotten")
			}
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
			index.wait("m_w")
			index.wait("m_x")
			assert.Equal(t, test.want, index.refuse("m_x"))
			_, held := index.holding("m_x")
			assert.False(t, held)
			assert.Empty(t, index.byNode)
			assert.Contains(t, index.waiting, "m_x", "the refused job stays waiting")
		})
	}
}

func TestNodeIndexVnodeHolders(t *testing.T) {
	index := newNodeIndex()
	for _, id := range []string{"m_b", "m_a"} {
		index.set(id, &nodeHolding{
			label: id,
			vnode: "db",
		}, vnodeOwnership{})
	}
	index.set("m_c", &nodeHolding{
		label: "m_c",
		vnode: "other",
	}, vnodeOwnership{})
	assert.Equal(t, []string{"m_a", "m_b"}, index.vnodeHolders("db"))
	index.set("m_a", nil, vnodeOwnership{})
	assert.Equal(t, []string{"m_b"}, index.vnodeHolders("db"))
	assert.Empty(t, index.vnodeHolders("none"))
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

func TestKeepsNodeHolding(t *testing.T) {
	config := func(status dyncfg.Status, payload string) *dyncfg.GraphConfig {
		return &dyncfg.GraphConfig{
			Status:  status.String(),
			Payload: []byte(payload),
		}
	}
	tests := map[string]struct {
		postimage *dyncfg.GraphConfig
		want      bool
	}{
		"removed": {
			want: false,
		},
		"disabled": {
			postimage: config(dyncfg.StatusDisabled, `{"ha":{"name":"a"}}`),
			want:      false,
		},
		"enabled with ha": {
			postimage: config(dyncfg.StatusAccepted, `{"ha":{"name":"a"}}`),
			want:      true,
		},
		"enabled with a vnode": {
			postimage: config(dyncfg.StatusAccepted, `{"vnode":"db"}`),
			want:      true,
		},
		"enabled without ha and vnode": {
			postimage: config(dyncfg.StatusAccepted, `{"update_every":1}`),
			want:      false,
		},
		"unparsable payload is left to the next build": {
			postimage: config(dyncfg.StatusAccepted, `{`),
			want:      true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, keepsNodeHolding(test.postimage))
		})
	}
}
