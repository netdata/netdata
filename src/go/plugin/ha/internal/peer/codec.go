// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// Wire formats. Every number is big-endian; every string is a one-byte length followed by its bytes.
//
// Metadata, gossiped by memberlist with every alive message (at most memberlist's 512 bytes):
//
//	version(1) state(1) epoch(8) unit count(4) unit digest(8) name(1+n)
//
// Unit list, sent by state exchange (memberlist push/pull and a reliable message on change):
//
//	version(1) kind(1) member ID(1+n) unit count(4) units: [ID(1+n) flags(1) node(16, with the node flag)]...
//
// Leaving notice, sent best effort to the alive members right before a graceful leave:
//
//	version(1) kind(1) member ID(1+n)
//
// Units are sorted by ID with no repeats. A unit whose node is known (the node its jobs report into, as the local
// consumers sent it) carries the node flag and the 16-byte node ID, which is never all zero. The digest is the FNV-1a 64-bit hash of the unit list from the unit count
// on, so a receiver can tell whether the list it holds is the one the metadata announces.
const (
	formatVersion byte = 1
	kindUnitList  byte = 1
	kindLeaving   byte = 2

	flagCollecting byte = 1
	flagNode       byte = 2

	nodeIDSize = 16

	maxString = 255
	// metaFixedSize is the metadata before the name.
	metaFixedSize = 1 + 1 + 8 + 4 + 8
	// MaxMetaSize is the largest metadata this codec produces: the fixed part and the longest name.
	MaxMetaSize = metaFixedSize + 1 + maxString
)

// MaxUnits bounds a unit list at the design target of units per group. A member never holds more units than its
// group, and the bound keeps the cost of decoding and evaluating a peer's list proportional to that target rather than
// to memberlist's 20 MB message limit. The units' source refuses a unit beyond it, so a member's list always encodes.
const MaxUnits = 10000

// Meta is what a member gossips about itself.
type Meta struct {
	State      decision.State
	Epoch      uint64
	UnitCount  uint32
	UnitDigest uint64
	// Name is the member's host name, for display.
	Name string
}

// NodeID is the node a unit's jobs report into.
type NodeID [nodeIDSize]byte

// UnitList is a member's unit list as it travels by state exchange.
type UnitList struct {
	Member string
	Units  []decision.HeldUnit
	// Nodes maps a unit of Units to its node, for the units whose node is known; nil when none is. A zero node
	// counts as unknown.
	Nodes map[string]NodeID
}

// EncodeMeta encodes metadata. A name longer than 255 bytes is cut at a character boundary.
func EncodeMeta(m Meta) ([]byte, error) {
	if !validState(m.State) {
		return nil, fmt.Errorf("invalid member state %d", m.State)
	}
	name := truncate(m.Name, maxString)
	if err := checkText(name, true); err != nil {
		return nil, fmt.Errorf("member name: %w", err)
	}
	b := make([]byte, 0, metaFixedSize+1+len(name))
	b = append(b, formatVersion, byte(m.State))
	b = binary.BigEndian.AppendUint64(b, m.Epoch)
	b = binary.BigEndian.AppendUint32(b, m.UnitCount)
	b = binary.BigEndian.AppendUint64(b, m.UnitDigest)
	b = appendString(b, name)
	return b, nil
}

// DecodeMeta decodes metadata. It rejects another version, an unknown state, a malformed name and trailing bytes.
func DecodeMeta(b []byte) (Meta, error) {
	r := reader{b: b}
	if v := r.byte(); r.err == nil && v != formatVersion {
		return Meta{}, fmt.Errorf("unsupported metadata version %d", v)
	}
	var m Meta
	state := decision.State(r.byte())
	m.Epoch = r.uint64()
	m.UnitCount = r.uint32()
	m.UnitDigest = r.uint64()
	m.Name = r.string()
	if err := r.finish(); err != nil {
		return Meta{}, fmt.Errorf("metadata: %w", err)
	}
	if !validState(state) {
		return Meta{}, fmt.Errorf("metadata: unknown member state %d", state)
	}
	m.State = state
	if err := checkText(m.Name, true); err != nil {
		return Meta{}, fmt.Errorf("metadata: member name: %w", err)
	}
	return m, nil
}

// EncodeUnitList encodes a member's unit list and returns it with its count and digest for the metadata. Units
// MUST be sorted by ID with no repeats, as decision.Decision.Self holds them.
func EncodeUnitList(l UnitList) (data []byte, count uint32, digest uint64, err error) {
	if err := checkID(l.Member); err != nil {
		return nil, 0, 0, fmt.Errorf("member ID: %w", err)
	}
	if len(l.Units) > MaxUnits {
		return nil, 0, 0, fmt.Errorf("%d units, more than %d", len(l.Units), MaxUnits)
	}
	b := []byte{formatVersion, kindUnitList}
	b = appendString(b, l.Member)
	start := len(b)
	b = binary.BigEndian.AppendUint32(b, uint32(len(l.Units)))
	for i, u := range l.Units {
		if err := CheckUnitID(u.ID); err != nil {
			return nil, 0, 0, fmt.Errorf("unit %d: %w", i, err)
		}
		if i > 0 && strings.Compare(l.Units[i-1].ID, u.ID) >= 0 {
			return nil, 0, 0, errors.New("units are not sorted without repeats")
		}
		b = appendString(b, u.ID)
		var flags byte
		if u.Collecting {
			flags |= flagCollecting
		}
		node, hasNode := l.Nodes[u.ID]
		hasNode = hasNode && node != NodeID{}
		if hasNode {
			flags |= flagNode
		}
		b = append(b, flags)
		if hasNode {
			b = append(b, node[:]...)
		}
	}
	return b, uint32(len(l.Units)), unitDigest(b[start:]), nil
}

// DecodeUnitList decodes a unit list and returns it with its digest. It rejects another version or kind, a
// malformed ID or unit, unknown flags, a zero node, units out of order or repeated, a count that does not match, and
// trailing bytes, before any unit list is built.
func DecodeUnitList(b []byte) (UnitList, uint64, error) {
	r := reader{b: b}
	if err := r.header(kindUnitList); err != nil {
		return UnitList{}, 0, err
	}
	member := r.string()
	start := r.off
	count := r.uint32()
	if r.err != nil {
		return UnitList{}, 0, fmt.Errorf("unit list: %w", r.err)
	}
	if err := checkID(member); err != nil {
		return UnitList{}, 0, fmt.Errorf("unit list: member ID: %w", err)
	}
	if count > MaxUnits {
		return UnitList{}, 0, fmt.Errorf("unit list: %d units, more than %d", count, MaxUnits)
	}
	// Every unit takes at least three bytes, so a count the message cannot hold is refused before allocating.
	if uint64(count)*3 > uint64(len(b)-r.off) {
		return UnitList{}, 0, errors.New("unit list: count exceeds the message")
	}
	units := make([]decision.HeldUnit, 0, count)
	var nodes map[string]NodeID
	for i := range count {
		id := r.string()
		flags := r.byte()
		var node NodeID
		if flags&flagNode != 0 {
			copy(node[:], r.take(nodeIDSize))
		}
		if r.err != nil {
			return UnitList{}, 0, fmt.Errorf("unit list: unit %d: %w", i, r.err)
		}
		if err := CheckUnitID(id); err != nil {
			return UnitList{}, 0, fmt.Errorf("unit list: unit %d: %w", i, err)
		}
		if flags&^(flagCollecting|flagNode) != 0 {
			return UnitList{}, 0, fmt.Errorf("unit list: unit %d: unknown flags %#x", i, flags)
		}
		if flags&flagNode != 0 {
			if node == (NodeID{}) {
				return UnitList{}, 0, fmt.Errorf("unit list: unit %d: zero node", i)
			}
			if nodes == nil {
				nodes = make(map[string]NodeID)
			}
			nodes[id] = node
		}
		if n := len(units); n > 0 && strings.Compare(units[n-1].ID, id) >= 0 {
			return UnitList{}, 0, errors.New("unit list: units are not sorted without repeats")
		}
		units = append(units, decision.HeldUnit{
			ID:         id,
			Collecting: flags&flagCollecting != 0,
		})
	}
	if err := r.finish(); err != nil {
		return UnitList{}, 0, fmt.Errorf("unit list: %w", err)
	}
	return UnitList{
		Member: member,
		Units:  units,
		Nodes:  nodes,
	}, unitDigest(b[start:]), nil
}

// EncodeLeaving encodes the notice that a member leaves the group.
func EncodeLeaving(member string) ([]byte, error) {
	if err := checkID(member); err != nil {
		return nil, fmt.Errorf("member ID: %w", err)
	}
	return appendString([]byte{formatVersion, kindLeaving}, member), nil
}

// DecodeLeaving decodes a leaving notice and returns the member that leaves.
func DecodeLeaving(b []byte) (string, error) {
	r := reader{b: b}
	if err := r.header(kindLeaving); err != nil {
		return "", err
	}
	member := r.string()
	if err := r.finish(); err != nil {
		return "", fmt.Errorf("leaving notice: %w", err)
	}
	if err := checkID(member); err != nil {
		return "", fmt.Errorf("leaving notice: member ID: %w", err)
	}
	return member, nil
}

// messageKind returns the kind of a message received outside state exchange.
func messageKind(b []byte) byte {
	if len(b) < 2 || b[0] != formatVersion {
		return 0
	}
	return b[1]
}

// CheckMemberID reports whether id can be a member ID on the wire: 1 to 255 bytes of printable UTF-8.
func CheckMemberID(id string) error {
	return checkID(id)
}

func unitDigest(b []byte) uint64 {
	h := fnv.New64a()
	_, _ = h.Write(b)
	return h.Sum64()
}

func validState(s decision.State) bool {
	switch s {
	case decision.StatePending, decision.StateStandby, decision.StateActive, decision.StateForcedStandby:
		return true
	default:
		return false
	}
}

func checkID(s string) error {
	if s == "" {
		return errors.New("empty")
	}
	return checkText(s, false)
}

// CheckUnitID reports why a unit list cannot carry the unit ID s: empty, longer than 255 bytes or not valid UTF-8.
func CheckUnitID(s string) error {
	if s == "" {
		return errors.New("empty unit ID")
	}
	if len(s) > maxString {
		return fmt.Errorf("unit ID exceeds %d bytes", maxString)
	}
	if !utf8.ValidString(s) {
		return errors.New("unit ID is not valid UTF-8")
	}
	return nil
}

// checkText accepts at most 255 bytes of valid UTF-8 with no control characters, and an empty string only when
// allowed.
func checkText(s string, emptyOK bool) error {
	switch {
	case s == "" && !emptyOK:
		return errors.New("empty")
	case len(s) > maxString:
		return fmt.Errorf("exceeds %d bytes", maxString)
	case !utf8.ValidString(s):
		return errors.New("not valid UTF-8")
	case strings.ContainsFunc(s, unicode.IsControl):
		return errors.New("contains control characters")
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func appendString(b []byte, s string) []byte {
	b = append(b, byte(len(s)))
	return append(b, s...)
}

// reader reads the wire format and remembers the first error.
type reader struct {
	b   []byte
	off int
	err error
}

// header reads the version and kind of a message and checks them.
func (r *reader) header(kind byte) error {
	if v := r.byte(); r.err == nil && v != formatVersion {
		return fmt.Errorf("unsupported message version %d", v)
	}
	if k := r.byte(); r.err == nil && k != kind {
		return fmt.Errorf("unexpected message kind %d", k)
	}
	return nil
}

func (r *reader) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if len(r.b)-r.off < n {
		r.err = errors.New("truncated")
		return nil
	}
	v := r.b[r.off : r.off+n]
	r.off += n
	return v
}

func (r *reader) byte() byte {
	if v := r.take(1); v != nil {
		return v[0]
	}
	return 0
}

func (r *reader) uint32() uint32 {
	if v := r.take(4); v != nil {
		return binary.BigEndian.Uint32(v)
	}
	return 0
}

func (r *reader) uint64() uint64 {
	if v := r.take(8); v != nil {
		return binary.BigEndian.Uint64(v)
	}
	return 0
}

func (r *reader) string() string {
	n := int(r.byte())
	return string(r.take(n))
}

func (r *reader) finish() error {
	if r.err != nil {
		return r.err
	}
	if r.off != len(r.b) {
		return errors.New("trailing bytes")
	}
	return nil
}
