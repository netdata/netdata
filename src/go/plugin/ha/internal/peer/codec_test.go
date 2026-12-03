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
		meta Meta
		want Meta
	}{
		"pending without a name": {
			meta: Meta{State: decision.StatePending},
			want: Meta{State: decision.StatePending},
		},
		"active with units": {
			meta: Meta{
				State:      decision.StateActive,
				Epoch:      1<<63 + 5,
				UnitCount:  10000,
				UnitDigest: 0xdeadbeef,
				Name:       "host-a",
			},
			want: Meta{
				State:      decision.StateActive,
				Epoch:      1<<63 + 5,
				UnitCount:  10000,
				UnitDigest: 0xdeadbeef,
				Name:       "host-a",
			},
		},
		"a long name is cut at a character boundary": {
			meta: Meta{
				State: decision.StateStandby,
				Name:  strings.Repeat("a", 254) + "é",
			},
			want: Meta{
				State: decision.StateStandby,
				Name:  strings.Repeat("a", 254),
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			b, err := EncodeMeta(tc.meta)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(b), MaxMetaSize)
			got, err := DecodeMeta(b)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMaxMetaFitsMemberlist(t *testing.T) {
	assert.LessOrEqual(t, MaxMetaSize, memberlist.MetaMaxSize)
}

func TestDecodeMetaRejects(t *testing.T) {
	valid, err := EncodeMeta(Meta{
		State: decision.StateActive,
		Epoch: 2,
		Name:  "host",
	})
	require.NoError(t, err)
	tests := map[string][]byte{
		"empty":             nil,
		"another version":   replaceByte(valid, 0, 2),
		"unknown state":     replaceByte(valid, 1, 9),
		"truncated":         valid[:len(valid)-1],
		"trailing bytes":    append(clone(valid), 0),
		"control in name":   replaceByte(valid, len(valid)-1, '\n'),
		"invalid UTF-8":     replaceByte(valid, len(valid)-1, 0xff),
		"name past the end": replaceByte(valid, metaFixedSize, 200),
	}
	for name, b := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeMeta(b)
			assert.Error(t, err)
		})
	}
}

func TestEncodeMetaRejects(t *testing.T) {
	tests := map[string]Meta{
		"unknown state":   {State: 9},
		"control in name": {State: decision.StatePending, Name: "a\x00b"},
	}
	for name, m := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := EncodeMeta(m)
			assert.Error(t, err)
		})
	}
}

func TestUnitListRoundTrip(t *testing.T) {
	tests := map[string]UnitList{
		"no units": {Member: "a", Units: []decision.HeldUnit{}},
		"units": {Member: "a", Units: []decision.HeldUnit{
			{ID: "job:nginx_local", Collecting: true},
			{ID: "job:redis"},
			{ID: "unit with spaces and é", Collecting: true},
		}},
	}
	for name, l := range tests {
		t.Run(name, func(t *testing.T) {
			b, count, digest, err := EncodeUnitList(l)
			require.NoError(t, err)
			assert.Equal(t, uint32(len(l.Units)), count)
			got, gotDigest, err := DecodeUnitList(b)
			require.NoError(t, err)
			assert.Equal(t, l, got)
			assert.Equal(t, digest, gotDigest)
		})
	}
}

func TestUnitListDigestFollowsUnits(t *testing.T) {
	encode := func(member string, units ...decision.HeldUnit) uint64 {
		_, _, digest, err := EncodeUnitList(UnitList{Member: member, Units: units})
		require.NoError(t, err)
		return digest
	}
	base := encode("a", decision.HeldUnit{ID: "u"})
	assert.Equal(t, base, encode("b", decision.HeldUnit{ID: "u"}), "the digest does not depend on the member")
	assert.NotEqual(t, base, encode("a", decision.HeldUnit{ID: "u", Collecting: true}))
	assert.NotEqual(t, base, encode("a", decision.HeldUnit{ID: "v"}))
	assert.NotEqual(t, base, encode("a"))
}

// The largest unit list the wire allows, maxUnits units of the longest IDs, stays far below memberlist's 20 MB limit
// for push/pull state and user messages.
func TestLargestUnitList(t *testing.T) {
	const units = maxUnits
	l := UnitList{Member: strings.Repeat("m", maxString)}
	for i := range units {
		id := fmt.Sprintf("%05d", i)
		l.Units = append(l.Units, decision.HeldUnit{
			ID:         id + strings.Repeat("u", maxString-len(id)),
			Collecting: i%2 == 0,
		})
	}
	b, count, _, err := EncodeUnitList(l)
	require.NoError(t, err)
	assert.Equal(t, uint32(units), count)
	assert.Equal(t, 2+1+maxString+4+units*(1+maxString+1), len(b))
	assert.Less(t, len(b), 3<<20)
	got, _, err := DecodeUnitList(b)
	require.NoError(t, err)
	assert.Equal(t, l, got)
}

func TestEncodeUnitListRejects(t *testing.T) {
	tests := map[string]UnitList{
		"empty member":       {Units: nil},
		"empty unit":         {Member: "a", Units: []decision.HeldUnit{{ID: ""}}},
		"long unit":          {Member: "a", Units: []decision.HeldUnit{{ID: strings.Repeat("u", maxString+1)}}},
		"unsorted units":     {Member: "a", Units: []decision.HeldUnit{{ID: "b"}, {ID: "a"}}},
		"repeated unit":      {Member: "a", Units: []decision.HeldUnit{{ID: "a"}, {ID: "a"}}},
		"invalid UTF-8 unit": {Member: "a", Units: []decision.HeldUnit{{ID: "\xff"}}},
		"control in member":  {Member: "a\tb"},
		"member over 255 B":  {Member: strings.Repeat("m", maxString+1)},
		"over the unit limit": func() UnitList {
			l := UnitList{Member: "a"}
			for i := range maxUnits + 1 {
				l.Units = append(l.Units, decision.HeldUnit{ID: fmt.Sprintf("%05d", i)})
			}
			return l
		}(),
	}
	for name, l := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := EncodeUnitList(l)
			assert.Error(t, err)
		})
	}
}

func TestDecodeUnitListRejects(t *testing.T) {
	valid, _, _, err := EncodeUnitList(UnitList{Member: "a", Units: []decision.HeldUnit{{ID: "u", Collecting: true}}})
	require.NoError(t, err)
	// Offsets in valid: version 0, kind 1, member 2-3, count 4-7, unit length 8, unit 9, flags 10.
	tests := map[string][]byte{
		"empty":                  nil,
		"another version":        replaceByte(valid, 0, 2),
		"another kind":           replaceByte(valid, 1, kindLeaving),
		"empty member":           append([]byte{formatVersion, kindUnitList, 0}, valid[4:]...),
		"unknown flags":          replaceByte(valid, 10, 2),
		"empty unit":             append(append(clone(valid[:8]), 0, 0), nil...),
		"truncated":              valid[:len(valid)-1],
		"trailing bytes":         append(clone(valid), 0),
		"count over the message": binary.BigEndian.AppendUint32(clone(valid[:4]), 1<<30),
		"count under the units":  append(binary.BigEndian.AppendUint32(clone(valid[:4]), 0), valid[8:]...),
		// Valid units, sorted and unique: only the unit limit refuses them.
		"count over the unit limit": func() []byte {
			b := binary.BigEndian.AppendUint32(clone(valid[:4]), maxUnits+1)
			for i := range maxUnits + 1 {
				b = append(append(b, 5), fmt.Sprintf("%05d", i)...)
				b = append(b, 0)
			}
			return b
		}(),
		"unsorted units": func() []byte {
			b := binary.BigEndian.AppendUint32(clone(valid[:4]), 2)
			b = append(b, 1, 'b', 0, 1, 'a', 0)
			return b
		}(),
	}
	for name, b := range tests {
		t.Run(name, func(t *testing.T) {
			_, _, err := DecodeUnitList(b)
			assert.Error(t, err)
		})
	}
}

func TestLeavingRoundTrip(t *testing.T) {
	b, err := EncodeLeaving("a")
	require.NoError(t, err)
	assert.Equal(t, kindLeaving, messageKind(b))
	member, err := DecodeLeaving(b)
	require.NoError(t, err)
	assert.Equal(t, "a", member)

	_, err = EncodeLeaving("")
	assert.Error(t, err)
	_, err = DecodeLeaving(append(b, 0))
	assert.Error(t, err)
	_, err = DecodeLeaving([]byte{formatVersion, kindLeaving, 0})
	assert.Error(t, err)
}

func FuzzDecodeMeta(f *testing.F) {
	valid, _ := EncodeMeta(Meta{State: decision.StateActive, Epoch: 1, Name: "host"})
	f.Add(valid)
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := DecodeMeta(b)
		if err != nil {
			return
		}
		again, err := EncodeMeta(m)
		require.NoError(t, err)
		assert.Equal(t, b, again)
	})
}

func FuzzDecodeUnitList(f *testing.F) {
	valid, _, _, _ := EncodeUnitList(UnitList{Member: "a", Units: []decision.HeldUnit{{ID: "u", Collecting: true}}})
	f.Add(valid)
	f.Fuzz(func(t *testing.T, b []byte) {
		l, digest, err := DecodeUnitList(b)
		if err != nil {
			return
		}
		again, count, againDigest, err := EncodeUnitList(l)
		require.NoError(t, err)
		assert.Equal(t, b, again)
		assert.Equal(t, uint32(len(l.Units)), count)
		assert.Equal(t, digest, againDigest)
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
