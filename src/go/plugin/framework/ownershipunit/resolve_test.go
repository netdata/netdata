// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The hash encoding is a compatibility contract between Agent versions: these
// identifiers MUST NOT change unless the domain string changes deliberately.
func TestTargetHash_Golden(t *testing.T) {
	tests := map[string]struct {
		input map[string]string
		want  string
	}{
		"one key": {
			input: map[string]string{"endpoint": "192.0.2.10"},
			want:  "13b53a0a955156fbb4be3ef2d80e1950",
		},
		"two keys": {
			input: map[string]string{"address": "db.example.com:3306", "network": "tcp"},
			want:  "e51012be59cce66ce7ee43f649e91393",
		},
		"empty value": {
			input: map[string]string{"address": ""},
			want:  "7b4f826a7123b29c8e57a3373834ed84",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := TargetHash(test.input)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Length prefixes keep key and value boundaries apart: moving bytes between
// a key and its value, or between two values, changes the hash.
func TestTargetHash_Boundaries(t *testing.T) {
	hash := func(in map[string]string) string {
		h, err := TargetHash(in)
		require.NoError(t, err)
		return h
	}
	assert.NotEqual(t, hash(map[string]string{"a": "bc"}), hash(map[string]string{"ab": "c"}))
	assert.NotEqual(t,
		hash(map[string]string{"a": "x", "b": "yz"}),
		hash(map[string]string{"a": "xy", "b": "z"}))
	assert.Len(t, hash(map[string]string{"a": "x"}), 2*targetHashBytes)
}

func TestTargetHash_Errors(t *testing.T) {
	tests := map[string]map[string]string{
		"empty":           {},
		"uppercase key":   {"Address": "x"},
		"key with dash":   {"server-address": "x"},
		"key with digits": {"1address": "x"},
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := TargetHash(input)
			assert.Error(t, err)
		})
	}
}

func TestResolve(t *testing.T) {
	const guid = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	enabled := &Option{Enabled: new(true)}
	declaring := func(ti TargetIdentity) Declare { return func() (TargetIdentity, error) { return ti, nil } }
	rejecting := func(err error) Declare { return func() (TargetIdentity, error) { return TargetIdentity{}, err } }
	target := TargetIdentity{Input: map[string]string{"endpoint": "192.0.2.10"}}
	targetHash, err := TargetHash(target.Input)
	require.NoError(t, err)
	label := Label{Plugin: "go.d", Module: "snmp", Job: "core"}

	tests := map[string]struct {
		job        Job
		declare    Declare
		want       Unit
		wantShared bool
		wantErr    string
	}{
		"not shared": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core"},
		},
		"disabled option": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Enabled: new(false), Name: "r1"}},
		},
		"manual name wins over everything": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Name: "r1", Group: "dc1"}},
			declare:    declaring(TargetIdentity{NodeGUID: guid, Input: target.Input}),
			want:       Unit{ID: "manual:r1", Group: "dc1", Node: guid, Label: label},
			wantShared: true,
		},
		"manual name with a declaration error leaves the node unknown": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Name: "r1"}},
			declare:    func() (TargetIdentity, error) { return TargetIdentity{}, errors.New("bad address") },
			want:       Unit{ID: "manual:r1", Label: label},
			wantShared: true,
		},
		"manual name with a configuration rejection fails": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Name: "r1"}},
			declare: rejecting(RejectConfig("threshold must be at least 1")),
			wantErr: "threshold must be at least 1",
		},
		"manual name with a wrapped configuration rejection fails": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Name: "r1"}},
			declare: rejecting(fmt.Errorf("declaring: %w", RejectConfig("threshold must be at least 1"))),
			wantErr: "threshold must be at least 1",
		},
		"configuration rejection": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			declare: rejecting(RejectConfig("threshold must be at least 1")),
			wantErr: "threshold must be at least 1",
		},
		"manual name with an invalid declared node leaves the node unknown": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Name: "r1"}},
			declare:    declaring(TargetIdentity{NodeGUID: "not-a-guid"}),
			want:       Unit{ID: "manual:r1", Label: label},
			wantShared: true,
		},
		"declared node": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			declare:    declaring(TargetIdentity{NodeGUID: strings.ToUpper(guid), Input: target.Input}),
			want:       Unit{ID: "node:" + guid, Node: guid, Label: label},
			wantShared: true,
		},
		"declared target": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			declare:    declaring(target),
			want:       Unit{ID: "target:go.d:snmp:" + targetHash, Label: label},
			wantShared: true,
		},
		"job name when nothing is declared": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			declare:    declaring(TargetIdentity{}),
			want:       Unit{ID: "job:go.d:snmp:core", Label: label},
			wantShared: true,
		},
		"job name for a collector without the capability": {
			job:        Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			want:       Unit{ID: "job:go.d:snmp:core", Label: label},
			wantShared: true,
		},
		"shared vnode, job unmarked": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core",
				Vnode: &Vnode{Name: "router", GUID: guid, Option: &Option{Enabled: new(true), Group: "dc1"}}},
			declare:    declaring(target),
			want:       Unit{ID: "node:" + guid, Group: "dc1", Node: guid, Label: label},
			wantShared: true,
		},
		"shared vnode with manual name": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core",
				Vnode: &Vnode{Name: "router", GUID: guid, Option: &Option{Name: "r1"}}},
			want:       Unit{ID: "manual:r1", Node: guid, Label: label},
			wantShared: true,
		},
		"unshared vnode": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core", Vnode: &Vnode{Name: "router", GUID: guid}},
		},
		"job option on a vnode job is rejected": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled,
				Vnode: &Vnode{Name: "router", GUID: guid}},
			wantErr: `the job reports into a vnode; set ha on the vnode definition instead`,
		},
		"job opt-out on a vnode job is rejected": {
			job: Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Enabled: new(false)},
				Vnode: &Vnode{Name: "router", GUID: guid, Option: enabled}},
			wantErr: `reports into a vnode`,
		},
		"invalid declared node": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			declare: declaring(TargetIdentity{NodeGUID: "not-a-guid"}),
			wantErr: "node GUID is not a valid UUID",
		},
		"declaration error": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: enabled},
			declare: func() (TargetIdentity, error) { return TargetIdentity{}, errors.New("bad address") },
			wantErr: "bad address",
		},
		"job name too long": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: strings.Repeat("j", 250), Option: enabled},
			wantErr: "set ha.name",
		},
		"job name with a NUL byte": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "co\x00re", Option: enabled},
			wantErr: "job name contains a NUL byte",
		},
		"invalid option": {
			job:     Job{Plugin: "go.d", Module: "snmp", Name: "core", Option: &Option{Group: "dc1"}},
			wantErr: "must set enabled or name",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, shared, err := Resolve(test.job, test.declare)

			if test.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantShared, shared)
			assert.Equal(t, test.want, got)
			if shared {
				assert.True(t, ownership.ValidUnitID(got.ID))
			}
		})
	}
}

// A collector is asked only for a shared job that does not report into a
// vnode: to decide the unit, or for a manual name to name the node.
func TestResolve_DeclaresOnlyWhenNeeded(t *testing.T) {
	tests := map[string]struct {
		job       Job
		wantCalls int
	}{
		"not shared": {
			job: Job{Plugin: "go.d", Module: "m", Name: "j"},
		},
		"manual name": {
			job:       Job{Plugin: "go.d", Module: "m", Name: "j", Option: &Option{Name: "x"}},
			wantCalls: 1,
		},
		"shared": {
			job:       Job{Plugin: "go.d", Module: "m", Name: "j", Option: &Option{Enabled: new(true)}},
			wantCalls: 1,
		},
		"vnode": {
			job: Job{Plugin: "go.d", Module: "m", Name: "j",
				Vnode: &Vnode{Name: "v", GUID: "3f2504e0-4f89-11d3-9a0c-0305e82c3301", Option: &Option{Enabled: new(true)}}},
		},
		"vnode with manual name": {
			job: Job{Plugin: "go.d", Module: "m", Name: "j",
				Vnode: &Vnode{Name: "v", GUID: "3f2504e0-4f89-11d3-9a0c-0305e82c3301", Option: &Option{Name: "x"}}},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			calls := 0
			declare := func() (TargetIdentity, error) { calls++; return TargetIdentity{}, nil }

			_, _, err := Resolve(test.job, declare)

			require.NoError(t, err)
			assert.Equal(t, test.wantCalls, calls)
		})
	}
}

func TestVnodeUnit(t *testing.T) {
	const guid = "3f2504e0-4f89-11d3-9a0c-0305e82c3301"
	tests := map[string]struct {
		vnode      Vnode
		want       Unit
		wantShared bool
		wantErr    string
	}{
		"not shared": {
			vnode: Vnode{Name: "router", GUID: guid},
		},
		"disabled": {
			vnode: Vnode{Name: "router", GUID: guid, Option: &Option{Enabled: new(false), Name: "r1"}},
		},
		"node unit, compact GUID": {
			vnode:      Vnode{Name: "router", GUID: "3f2504e04f8911d39a0c0305e82c3301", Option: &Option{Enabled: new(true), Group: "dc1"}},
			want:       Unit{ID: "node:" + guid, Group: "dc1", Node: guid},
			wantShared: true,
		},
		"manual name": {
			vnode:      Vnode{Name: "router", GUID: guid, Option: &Option{Name: "r1"}},
			want:       Unit{ID: "manual:r1", Node: guid},
			wantShared: true,
		},
		"invalid GUID": {
			vnode:   Vnode{Name: "router", GUID: "not-a-guid", Option: &Option{Enabled: new(true)}},
			wantErr: "vnode: node GUID is not a valid UUID",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, shared, err := test.vnode.Unit()

			if test.wantErr != "" {
				require.EqualError(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantShared, shared)
			assert.Equal(t, test.want, got)
		})
	}
}
