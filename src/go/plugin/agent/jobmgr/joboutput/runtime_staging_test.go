// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pinGUIDA = "11111111-1111-4111-8111-111111111111"
	pinGUIDB = "22222222-2222-4222-8222-222222222222"
)

func pinSnapshot(guid, hostname string, ha *ownershipunit.Option, revision uint64) jobruntime.VnodeSnapshot {
	return jobruntime.VnodeSnapshot{
		Vnode: &vnodes.VirtualNode{
			Name:     "db",
			Hostname: hostname,
			GUID:     guid,
		},
		HA:          ha,
		Incarnation: 1,
		Revision:    revision,
	}
}

func pinHolding(built jobruntime.VnodeSnapshot) *nodeHolding {
	config := confgroup.Config{
		"module": "test",
		"name":   "job",
		"vnode":  "db",
	}
	return holdingOf(config, nil, vnodeOwnershipOf(built))
}

// A pinned lookup hides the vnode while it is shared differently from how
// the job was built; every other edit passes through live.
func TestPinVnodeLookup(t *testing.T) {
	shared := func(name string) *ownershipunit.Option { return &ownershipunit.Option{Name: name} }
	tests := map[string]struct {
		built  jobruntime.VnodeSnapshot
		now    jobruntime.VnodeSnapshot
		found  bool // the vnode exists now
		gated  bool
		wantOK bool
	}{
		"shared as built": {
			built:  pinSnapshot(pinGUIDA, "db", shared("old"), 1),
			now:    pinSnapshot(pinGUIDA, "db2", shared("old"), 2),
			found:  true,
			gated:  true,
			wantOK: true,
		},
		"unshared GUID edit": {
			built:  pinSnapshot(pinGUIDA, "db", nil, 1),
			now:    pinSnapshot(pinGUIDB, "db", nil, 2),
			found:  true,
			gated:  true,
			wantOK: true,
		},
		"reshared": {
			built: pinSnapshot(pinGUIDA, "db", shared("old"), 1),
			now:   pinSnapshot(pinGUIDA, "db", shared("new"), 2),
			found: true,
			gated: true,
		},
		"shared vnode moved to another node": {
			built: pinSnapshot(pinGUIDA, "db", shared("old"), 1),
			now:   pinSnapshot(pinGUIDB, "db", shared("old"), 2),
			found: true,
			gated: true,
		},
		"unshared": {
			built: pinSnapshot(pinGUIDA, "db", shared("old"), 1),
			now:   pinSnapshot(pinGUIDA, "db", nil, 2),
			found: true,
			gated: true,
		},
		"shared since the build": {
			built: pinSnapshot(pinGUIDA, "db", nil, 1),
			now:   pinSnapshot(pinGUIDA, "db", shared("old"), 2),
			found: true,
			gated: true,
		},
		"reshared without a gate": {
			built:  pinSnapshot(pinGUIDA, "db", shared("old"), 1),
			now:    pinSnapshot(pinGUIDB, "db", nil, 2),
			found:  true,
			wantOK: true,
		},
		"vnode not found": {
			built: pinSnapshot(pinGUIDA, "db", shared("old"), 1),
			gated: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			live := func(string) (jobruntime.VnodeSnapshot, bool) {
				if !test.found {
					return jobruntime.VnodeSnapshot{}, false
				}
				return test.now, true
			}
			lookup := pinVnodeLookup(live, pinHolding(test.built), test.gated)
			got, ok := lookup("db")
			assert.Equal(t, test.wantOK, ok)
			if test.wantOK {
				assert.Equal(t, test.now, got)
			} else {
				assert.Equal(t, jobruntime.VnodeSnapshot{}, got)
			}
		})
	}
}

// A pinned lookup decides per snapshot revision: an edit back to the sharing
// the job was built with is live again.
func TestPinVnodeLookupFollowsRevisions(t *testing.T) {
	built := pinSnapshot(pinGUIDA, "db", &ownershipunit.Option{Name: "old"}, 1)
	now := built
	lookup := pinVnodeLookup(func(string) (jobruntime.VnodeSnapshot, bool) { return now, true }, pinHolding(built), true)

	_, ok := lookup("db")
	require.True(t, ok)
	now = pinSnapshot(pinGUIDA, "db", &ownershipunit.Option{Name: "new"}, 2)
	_, ok = lookup("db")
	require.False(t, ok)
	now = pinSnapshot(pinGUIDA, "db3", &ownershipunit.Option{Name: "old"}, 3)
	got, ok := lookup("db")
	require.True(t, ok)
	assert.Equal(t, now, got)
}

// The ownership a vnode snapshot decides equals the ownership its
// configuration decides: the trigger reads the configuration, the output
// pin the snapshot. An SNMP vnode without a guid derives the same GUID on
// both sides.
func TestVnodeSnapshotOwnershipMatchesConfig(t *testing.T) {
	tests := map[string]*vnodes.Config{
		"guid": {
			VirtualNode: vnodes.VirtualNode{
				Name:     "db",
				Hostname: "db",
				GUID:     pinGUIDA,
			},
			HA: &ownershipunit.Option{Name: "db"},
		},
		"snmp derived guid": snmpVnodeConfig("router", "192.0.2.10", &ownershipunit.Option{Name: "router"}),
	}
	for name, config := range tests {
		t.Run(name, func(t *testing.T) {
			snapshot := jobruntime.VnodeSnapshot{
				Vnode: config.Resolve(&vnodes.Metadata{}),
				HA:    config.HA.Copy(),
			}
			require.NotEmpty(t, config.IdentityGUID())
			assert.Equal(t, vnodeConfigOwnership(config), vnodeOwnershipOf(snapshot))
		})
	}
}

// The live vnode lookup runs on every collection of a vnode job. A pinned
// lookup adds no allocation: a vnode without ha passes through, and a shared
// vnode compares its ownership only when its revision changes. Timing is a
// local trend, not a CI gate.
func BenchmarkStagedVnodeLookup(b *testing.B) {
	cases := map[string]jobruntime.VnodeSnapshot{
		"no ha":                 pinSnapshot(pinGUIDA, "db", nil, 1),
		"ha unchanged revision": pinSnapshot(pinGUIDA, "db", &ownershipunit.Option{Name: "db"}, 1),
	}
	for name, snapshot := range cases {
		b.Run(name, func(b *testing.B) {
			stage := newStagedVNodeLookup("db", snapshot)
			live := func(string) (jobruntime.VnodeSnapshot, bool) { return snapshot, true }
			require.NoError(b, stage.attach(pinVnodeLookup(live, pinHolding(snapshot), true)))
			require.Zero(b, testing.AllocsPerRun(100, func() {
				if _, ok := stage.Lookup("db"); !ok {
					b.Fatal("the vnode is hidden")
				}
			}))
			b.ReportAllocs()
			for b.Loop() {
				if _, ok := stage.Lookup("db"); !ok {
					b.Fatal("the vnode is hidden")
				}
			}
		})
	}
}
