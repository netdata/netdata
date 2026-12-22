// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// Wire formats. Every number is big-endian; every string is a one-byte length followed by its bytes.
//
// Metadata, gossiped by memberlist with every alive message (at most memberlist's 512 bytes):
//
//	version(1) role(1) epoch(8) name(1+n)
//
// Unit list, sent by state exchange (memberlist push/pull and a reliable message on change):
//
//	version(1) kind(1) member ID(1+n) incarnation(8) sequence(8) unit count(4)
//	units: [ID(1+n) flags(1) node(16, with the node flag)]...
//
// Leaving notice, sent best effort to the alive members right before a graceful leave:
//
//	version(1) kind(1) member ID(1+n)
//
// Identity request and reply, sent only to verify an alternate join address:
//
//	version(1) kind(1) token(16) join address(1+n) sender member ID(1+n) sender advertised address(1+n)
//
// The incarnation is chosen at random by each runtime of a member and the sequence counts that runtime's lists from 1,
// so a receiver can tell a member's newer list from an older one that arrives after it. Units are sorted by ID with
// no repeats. A unit whose node is known (the node its jobs report into, as the local
// consumers sent it) carries the node flag and the 16-byte node ID, which is never all zero.
const (
	formatVersion       byte = 2
	kindUnitList        byte = 1
	kindLeaving         byte = 2
	kindIdentityRequest byte = 3
	kindIdentityReply   byte = 4

	flagCollecting byte = 1
	flagNode       byte = 2

	nodeIDSize = 16

	maxString = 255
	// metaFixedSize is the metadata before the name.
	metaFixedSize = 1 + 1 + 8
	// maxMetaSize is the largest metadata this codec produces: the fixed part and the longest name.
	maxMetaSize = metaFixedSize + 1 + maxString
)

// MaxUnits bounds a unit list at the design target of units per group. A member never holds more units than its
// group, and the bound keeps the cost of decoding and evaluating a peer's list proportional to that target rather than
// to memberlist's 20 MB message limit. The units' source refuses a unit beyond it, so a member's list always encodes.
const MaxUnits = 10000

// meta is what a member gossips about itself.
type meta struct {
	Role  decision.Role
	Epoch uint64
	// Name is the member's host name, for display.
	Name string
}

// NodeID is the node a unit's jobs report into.
type NodeID [nodeIDSize]byte

// unitList is a member's unit list as it travels by state exchange.
type unitList struct {
	Member string
	// Incarnation identifies the runtime of the member that made the list; Sequence orders that runtime's lists.
	Incarnation uint64
	Sequence    uint64
	Units       []decision.AdvertisedUnit
	// Nodes maps a unit of Units to its node, for the units whose node is known; nil when none is. A zero node
	// counts as unknown.
	Nodes map[string]NodeID
}

// encodeMeta encodes metadata. A name longer than 255 bytes is cut at a character boundary.
func encodeMeta(m meta) ([]byte, error) {
	if !validRole(m.Role) {
		return nil, fmt.Errorf("invalid member role %d", m.Role)
	}
	name := truncate(m.Name, maxString)
	if err := checkText(name, true); err != nil {
		return nil, fmt.Errorf("member name: %w", err)
	}
	b := make([]byte, 0, metaFixedSize+1+len(name))
	b = append(b, formatVersion, byte(m.Role))
	b = binary.BigEndian.AppendUint64(b, m.Epoch)
	b = appendString(b, name)
	return b, nil
}

// decodeMeta decodes metadata. It rejects another version, an unknown role, a malformed name and trailing bytes.
func decodeMeta(b []byte) (meta, error) {
	r := reader{b: b}
	if v := r.byte(); r.err == nil && v != formatVersion {
		return meta{}, fmt.Errorf("unsupported metadata version %d", v)
	}
	var m meta
	role := decision.Role(r.byte())
	m.Epoch = r.uint64()
	m.Name = r.string()
	if err := r.finish(); err != nil {
		return meta{}, fmt.Errorf("metadata: %w", err)
	}
	if !validRole(role) {
		return meta{}, fmt.Errorf("metadata: unknown member role %d", role)
	}
	m.Role = role
	if err := checkText(m.Name, true); err != nil {
		return meta{}, fmt.Errorf("metadata: member name: %w", err)
	}
	return m, nil
}

// encodeUnitList encodes a member's unit list. Units MUST be sorted by ID with no repeats, as decision.Decision.Self
// holds them.
func encodeUnitList(l unitList) ([]byte, error) {
	if err := checkID(l.Member); err != nil {
		return nil, fmt.Errorf("member ID: %w", err)
	}
	if len(l.Units) > MaxUnits {
		return nil, fmt.Errorf("%d units, more than %d", len(l.Units), MaxUnits)
	}
	b := []byte{formatVersion, kindUnitList}
	b = appendString(b, l.Member)
	b = binary.BigEndian.AppendUint64(b, l.Incarnation)
	b = binary.BigEndian.AppendUint64(b, l.Sequence)
	b = binary.BigEndian.AppendUint32(b, uint32(len(l.Units)))
	for i, u := range l.Units {
		if err := CheckUnitID(u.ID); err != nil {
			return nil, fmt.Errorf("unit %d: %w", i, err)
		}
		if i > 0 && strings.Compare(l.Units[i-1].ID, u.ID) >= 0 {
			return nil, errors.New("units are not sorted without repeats")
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
	return b, nil
}

// decodeUnitList decodes a unit list. It rejects another version or kind, a
// malformed ID or unit, unknown flags, a zero node, units out of order or repeated, a count that does not match, and
// trailing bytes, before any unit list is built.
func decodeUnitList(b []byte) (unitList, error) {
	r := reader{b: b}
	if err := r.header(kindUnitList); err != nil {
		return unitList{}, err
	}
	member := r.string()
	incarnation := r.uint64()
	sequence := r.uint64()
	count := r.uint32()
	if r.err != nil {
		return unitList{}, fmt.Errorf("unit list: %w", r.err)
	}
	if err := checkID(member); err != nil {
		return unitList{}, fmt.Errorf("unit list: member ID: %w", err)
	}
	if count > MaxUnits {
		return unitList{}, fmt.Errorf("unit list: %d units, more than %d", count, MaxUnits)
	}
	// Every unit takes at least three bytes, so a count the message cannot hold is refused before allocating.
	if uint64(count)*3 > uint64(len(b)-r.off) {
		return unitList{}, errors.New("unit list: count exceeds the message")
	}
	units := make([]decision.AdvertisedUnit, 0, count)
	var nodes map[string]NodeID
	for i := range count {
		id := r.string()
		flags := r.byte()
		var node NodeID
		if flags&flagNode != 0 {
			copy(node[:], r.take(nodeIDSize))
		}
		if r.err != nil {
			return unitList{}, fmt.Errorf("unit list: unit %d: %w", i, r.err)
		}
		if err := CheckUnitID(id); err != nil {
			return unitList{}, fmt.Errorf("unit list: unit %d: %w", i, err)
		}
		if flags&^(flagCollecting|flagNode) != 0 {
			return unitList{}, fmt.Errorf("unit list: unit %d: unknown flags %#x", i, flags)
		}
		if flags&flagNode != 0 {
			if node == (NodeID{}) {
				return unitList{}, fmt.Errorf("unit list: unit %d: zero node", i)
			}
			if nodes == nil {
				nodes = make(map[string]NodeID)
			}
			nodes[id] = node
		}
		if n := len(units); n > 0 && strings.Compare(units[n-1].ID, id) >= 0 {
			return unitList{}, errors.New("unit list: units are not sorted without repeats")
		}
		units = append(units, decision.AdvertisedUnit{
			ID:         id,
			Collecting: flags&flagCollecting != 0,
		})
	}
	if err := r.finish(); err != nil {
		return unitList{}, fmt.Errorf("unit list: %w", err)
	}
	return unitList{
		Member:      member,
		Incarnation: incarnation,
		Sequence:    sequence,
		Units:       units,
		Nodes:       nodes,
	}, nil
}

// encodeLeaving encodes the notice that a member leaves the group.
func encodeLeaving(member string) ([]byte, error) {
	if err := checkID(member); err != nil {
		return nil, fmt.Errorf("member ID: %w", err)
	}
	return appendString([]byte{formatVersion, kindLeaving}, member), nil
}

// decodeLeaving decodes a leaving notice and returns the member that leaves.
func decodeLeaving(b []byte) (string, error) {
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

// Both senders use their validated local ID and numeric advertised address.
type identityMessage struct {
	token   [16]byte
	via     string
	member  string
	address string
}

func (msg identityMessage) encode(kind byte) []byte {
	b := append([]byte{formatVersion, kind}, msg.token[:]...)
	b = appendString(b, msg.via)
	return appendString(appendString(b, msg.member), msg.address)
}

func decodeIdentity(b []byte, kind byte) (identityMessage, error) {
	r := reader{b: b}
	if err := r.header(kind); err != nil {
		return identityMessage{}, err
	}
	var msg identityMessage
	copy(msg.token[:], r.take(len(msg.token)))
	msg.via = r.string()
	msg.member = r.string()
	msg.address = r.string()
	if err := r.finish(); err != nil {
		return identityMessage{}, err
	}
	if err := checkID(msg.member); err != nil {
		return identityMessage{}, err
	}
	if _, _, err := splitIPPort(msg.via); err != nil {
		return identityMessage{}, errors.New("invalid join address")
	}
	if _, _, err := splitIPPort(msg.address); err != nil {
		return identityMessage{}, errors.New("invalid advertised address")
	}
	return msg, nil
}

// messageKind returns the kind of a message received outside state exchange.
func messageKind(b []byte) byte {
	if len(b) < 2 || b[0] != formatVersion {
		return 0
	}
	return b[1]
}

func validRole(s decision.Role) bool {
	switch s {
	case decision.RolePending, decision.RoleStandby, decision.RoleActive, decision.RoleForcedStandby:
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
