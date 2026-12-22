// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/memberlist"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

func TestMetaRoundTrip(t *testing.T) {
	tests := map[string]struct {
		meta meta
		want meta
	}{
		"pending without a name": {
			meta: meta{Role: decision.RolePending},
			want: meta{Role: decision.RolePending},
		},
		"active with a high epoch": {
			meta: meta{
				Role:  decision.RoleActive,
				Epoch: 1<<63 + 5,
				Name:  "host-a",
			},
			want: meta{
				Role:  decision.RoleActive,
				Epoch: 1<<63 + 5,
				Name:  "host-a",
			},
		},
		"forced standby keeps its epoch and has no units": {
			meta: meta{Role: decision.RoleForcedStandby, Epoch: 7, Name: "host-b"},
			want: meta{Role: decision.RoleForcedStandby, Epoch: 7, Name: "host-b"},
		},
		"a long name is cut at a character boundary": {
			meta: meta{
				Role: decision.RoleStandby,
				Name: strings.Repeat("a", 254) + "é",
			},
			want: meta{
				Role: decision.RoleStandby,
				Name: strings.Repeat("a", 254),
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			b, err := encodeMeta(tc.meta)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(b), maxMetaSize)
			got, err := decodeMeta(b)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMaxMetaFitsMemberlist(t *testing.T) {
	assert.LessOrEqual(t, maxMetaSize, memberlist.MetaMaxSize)
}

func TestDecodeMetaRejects(t *testing.T) {
	valid, err := encodeMeta(meta{
		Role:  decision.RoleActive,
		Epoch: 2,
		Name:  "host",
	})
	require.NoError(t, err)
	tests := map[string][]byte{
		"empty":             nil,
		"another version":   replaceByte(valid, 0, formatVersion+1),
		"unknown role":      replaceByte(valid, 1, 9),
		"truncated":         valid[:len(valid)-1],
		"trailing bytes":    append(clone(valid), 0),
		"control in name":   replaceByte(valid, len(valid)-1, '\n'),
		"invalid UTF-8":     replaceByte(valid, len(valid)-1, 0xff),
		"name past the end": replaceByte(valid, metaFixedSize, 200),
	}
	for name, b := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := decodeMeta(b)
			assert.Error(t, err)
		})
	}
}

func TestEncodeMetaRejects(t *testing.T) {
	tests := map[string]meta{
		"unknown role":    {Role: 9},
		"control in name": {Role: decision.RolePending, Name: "a\x00b"},
	}
	for name, m := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := encodeMeta(m)
			assert.Error(t, err)
		})
	}
}

func TestUnitListRoundTrip(t *testing.T) {
	tests := map[string]unitList{
		"no units": {Member: "a", Units: []decision.AdvertisedUnit{}},
		"units": {Member: "a", Units: []decision.AdvertisedUnit{
			{ID: "job:nginx_local", Collecting: true},
			{ID: "job:redis"},
			{ID: "unit with spaces and é", Collecting: true},
		}},
		"units with nodes": {
			Member: "a",
			Units:  []decision.AdvertisedUnit{{ID: "node:x", Collecting: true}, {ID: "target:y"}, {ID: "z"}},
			Nodes:  map[string]NodeID{"node:x": {1}, "target:y": {15: 0xff}},
		},
	}
	for name, l := range tests {
		t.Run(name, func(t *testing.T) {
			b, err := encodeUnitList(l)
			require.NoError(t, err)
			got, err := decodeUnitList(b)
			require.NoError(t, err)
			assert.Equal(t, l, got)
		})
	}
}

// A zero node is an unknown node: it is not sent, and nodes of units outside the list are ignored.
func TestUnitListOmitsUnknownNodes(t *testing.T) {
	b, err := encodeUnitList(unitList{
		Member: "a",
		Units:  []decision.AdvertisedUnit{{ID: "u"}},
		Nodes:  map[string]NodeID{"u": {}, "v": {1}},
	})
	require.NoError(t, err)
	plain, err := encodeUnitList(unitList{Member: "a", Units: []decision.AdvertisedUnit{{ID: "u"}}})
	require.NoError(t, err)
	assert.Equal(t, plain, b)
}

// The largest unit list the wire allows, MaxUnits units of the longest IDs, each with a node, stays far below
// memberlist's 20 MB limit for push/pull state and user messages.
func TestLargestUnitList(t *testing.T) {
	const units = MaxUnits
	l := unitList{Member: strings.Repeat("m", maxString), Nodes: make(map[string]NodeID)}
	for i := range units {
		id := fmt.Sprintf("%05d", i)
		id += strings.Repeat("u", maxString-len(id))
		l.Units = append(l.Units, decision.AdvertisedUnit{
			ID:         id,
			Collecting: i%2 == 0,
		})
		l.Nodes[id] = NodeID{0: 1, 15: byte(i)}
	}
	b, err := encodeUnitList(l)
	require.NoError(t, err)
	assert.Equal(t, 2+1+maxString+8+8+4+units*(1+maxString+1+nodeIDSize), len(b))
	assert.Less(t, len(b), 3<<20)
	got, err := decodeUnitList(b)
	require.NoError(t, err)
	assert.Equal(t, l, got)
}

func TestEncodeUnitListRejects(t *testing.T) {
	tests := map[string]unitList{
		"empty member":       {Units: nil},
		"empty unit":         {Member: "a", Units: []decision.AdvertisedUnit{{ID: ""}}},
		"long unit":          {Member: "a", Units: []decision.AdvertisedUnit{{ID: strings.Repeat("u", maxString+1)}}},
		"unsorted units":     {Member: "a", Units: []decision.AdvertisedUnit{{ID: "b"}, {ID: "a"}}},
		"repeated unit":      {Member: "a", Units: []decision.AdvertisedUnit{{ID: "a"}, {ID: "a"}}},
		"invalid UTF-8 unit": {Member: "a", Units: []decision.AdvertisedUnit{{ID: "\xff"}}},
		"control in member":  {Member: "a\tb"},
		"member over 255 B":  {Member: strings.Repeat("m", maxString+1)},
		"over the unit limit": func() unitList {
			l := unitList{Member: "a"}
			for i := range MaxUnits + 1 {
				l.Units = append(l.Units, decision.AdvertisedUnit{ID: fmt.Sprintf("%05d", i)})
			}
			return l
		}(),
	}
	for name, l := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := encodeUnitList(l)
			assert.Error(t, err)
		})
	}
}

func TestDecodeUnitListRejects(t *testing.T) {
	valid, err := encodeUnitList(unitList{Member: "a", Units: []decision.AdvertisedUnit{{ID: "u", Collecting: true}}})
	require.NoError(t, err)
	// Offsets in valid: version 0, kind 1, member 2-3, incarnation 4-11, sequence 12-19, count 20-23, unit length 24,
	// unit 25, flags 26.
	// Each case names the guard that refuses it, so a case another guard happens to refuse does not hide a gap.
	tests := map[string]struct {
		msg     []byte
		wantErr string
	}{
		"empty": {
			msg:     nil,
			wantErr: "truncated",
		},
		"another version": {
			msg:     replaceByte(valid, 0, formatVersion+1),
			wantErr: fmt.Sprintf("unsupported message version %d", formatVersion+1),
		},
		"another kind": {
			msg:     replaceByte(valid, 1, kindLeaving),
			wantErr: "unexpected message kind",
		},
		"empty member": {
			msg:     append([]byte{formatVersion, kindUnitList, 0}, valid[4:]...),
			wantErr: "unit list: member ID: empty",
		},
		"unknown flags": {
			msg:     replaceByte(valid, 26, 4),
			wantErr: "unit list: unit 0: unknown flags 0x4",
		},
		"zero node": {
			msg:     append(replaceByte(valid, 26, flagNode), make([]byte, nodeIDSize)...),
			wantErr: "unit list: unit 0: zero node",
		},
		"truncated node": {
			msg:     append(replaceByte(valid, 26, flagNode), 1, 2, 3),
			wantErr: "unit list: unit 0: truncated",
		},
		// A byte past the unit keeps the message large enough for the size guard.
		"empty unit": {
			msg:     append(clone(valid[:24]), 0, 0, 0),
			wantErr: "unit list: unit 0: empty unit ID",
		},
		"truncated": {
			msg:     append(clone(valid[:24]), 5, 'a', 'b'),
			wantErr: "unit list: unit 0: truncated",
		},
		"trailing bytes": {
			msg:     append(clone(valid), 0),
			wantErr: "unit list: trailing bytes",
		},
		// Within the unit limit, so only the message-size guard refuses it before allocating.
		"count over the message": {
			msg:     binary.BigEndian.AppendUint32(clone(valid[:20]), MaxUnits),
			wantErr: "unit list: count exceeds the message",
		},
		"count under the units": {
			msg:     append(binary.BigEndian.AppendUint32(clone(valid[:20]), 0), valid[24:]...),
			wantErr: "unit list: trailing bytes",
		},
		// Valid units, sorted and unique: only the unit limit refuses them.
		"count over the unit limit": {
			msg: func() []byte {
				b := binary.BigEndian.AppendUint32(clone(valid[:20]), MaxUnits+1)
				for i := range MaxUnits + 1 {
					b = append(append(b, 5), fmt.Sprintf("%05d", i)...)
					b = append(b, 0)
				}
				return b
			}(),
			wantErr: fmt.Sprintf("unit list: %d units, more than %d", MaxUnits+1, MaxUnits),
		},
		"unsorted units": {
			msg: func() []byte {
				b := binary.BigEndian.AppendUint32(clone(valid[:20]), 2)
				b = append(b, 1, 'b', 0, 1, 'a', 0)
				return b
			}(),
			wantErr: "unit list: units are not sorted without repeats",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := decodeUnitList(tc.msg)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestLeavingRoundTrip(t *testing.T) {
	b, err := encodeLeaving("a")
	require.NoError(t, err)
	assert.Equal(t, kindLeaving, messageKind(b))
	member, err := decodeLeaving(b)
	require.NoError(t, err)
	assert.Equal(t, "a", member)

	_, err = encodeLeaving("")
	assert.Error(t, err)
	_, err = decodeLeaving(append(b, 0))
	assert.Error(t, err)
	_, err = decodeLeaving([]byte{formatVersion, kindLeaving, 0})
	assert.Error(t, err)
}

func TestIdentityMessages(t *testing.T) {
	msg := identityMessage{
		member:  "a",
		address: "[::1]:7950",
		via:     "127.0.0.1:7951",
		token:   [16]byte{1, 2, 3},
	}
	for _, kind := range []byte{kindIdentityRequest, kindIdentityReply} {
		b := msg.encode(kind)
		assert.Equal(t, kind, messageKind(b))
		got, err := decodeIdentity(b, kind)
		require.NoError(t, err)
		assert.Equal(t, msg, got)
	}

	valid := msg.encode(kindIdentityReply)
	for name, b := range map[string][]byte{
		"wrong version":       replaceByte(valid, 0, formatVersion+1),
		"wrong kind":          msg.encode(kindIdentityRequest),
		"truncated token":     valid[:10],
		"trailing bytes":      append(clone(valid), 0),
		"empty ID":            (identityMessage{via: msg.via, address: msg.address}).encode(kindIdentityReply),
		"non-numeric address": (identityMessage{member: "a", via: msg.via, address: "peer.test:7950"}).encode(kindIdentityReply),
		"no join address":     (identityMessage{member: "a", address: msg.address}).encode(kindIdentityReply),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeIdentity(b, kindIdentityReply)
			assert.Error(t, err)
		})
	}
}

func FuzzDecodeMeta(f *testing.F) {
	valid, _ := encodeMeta(meta{Role: decision.RoleActive, Epoch: 1, Name: "host"})
	f.Add(valid)
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := decodeMeta(b)
		if err != nil {
			return
		}
		again, err := encodeMeta(m)
		require.NoError(t, err)
		assert.Equal(t, b, again)
	})
}

func FuzzDecodeUnitList(f *testing.F) {
	valid, _ := encodeUnitList(unitList{Member: "a", Units: []decision.AdvertisedUnit{{ID: "u", Collecting: true}}})
	f.Add(valid)
	withNode, _ := encodeUnitList(unitList{
		Member: "a",
		Units:  []decision.AdvertisedUnit{{ID: "u"}, {ID: "v", Collecting: true}},
		Nodes:  map[string]NodeID{"v": {1}},
	})
	f.Add(withNode)
	f.Fuzz(func(t *testing.T, b []byte) {
		l, err := decodeUnitList(b)
		if err != nil {
			return
		}
		again, err := encodeUnitList(l)
		require.NoError(t, err)
		assert.Equal(t, b, again)
	})
}

func replaceByte(b []byte, i int, v byte) []byte {
	b = clone(b)
	b[i] = v
	return b
}

func clone(b []byte) []byte {
	return append([]byte(nil), b...)
}
