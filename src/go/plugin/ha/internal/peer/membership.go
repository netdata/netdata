// SPDX-License-Identifier: GPL-3.0-or-later

// Package peer connects the members of one high availability group over hashicorp/memberlist: it finds the
// configured peers, detects failure, carries what each member advertises, and reports the view to the group runtime.
// See ../../ARCHITECTURE.md for the wire, security and timing rules.
package peer

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// KeySize is the size of the group key: AES-256.
const KeySize = 32

// Timing derived from the failure timeout, for a group of n configured members (see ProbeInterval):
//
//   - memberlist probes one other member per probe interval, in rounds over a shuffled list, so after a member falls
//     silent this member starts probing it within probeWait(n) probe intervals;
//   - the probe fails within one more probe interval (direct ping, then indirect pings, until the interval ends);
//   - the suspicion then lasts suspicionMult x max(1, log10 n) probe intervals, with no extension (the maximum
//     suspicion multiplier is 1) and no slowdown of a degraded member (the maximum awareness multiplier is 1).
//
// The probe interval is the failure timeout divided by the sum, so this member declares a silent member failed within
// the failure timeout for every group size. The probe timeout is half the probe interval.
const (
	suspicionMult     = 4
	maxGossipInterval = 200 * time.Millisecond
	pushPullInterval  = 30 * time.Second
	// gossipToTheDeadTime is how long memberlist keeps a dead node; a departed member stays in the view as long.
	gossipToTheDeadTime = pushPullInterval
	leaveTimeout        = time.Second
	labelPrefix         = "netdata-ha:"
	logLimitWindow      = time.Minute
)

// Config configures the membership of one member in one group.
type Config struct {
	// Group is the group name. It is the memberlist label, authenticated with the key, so traffic of another group
	// is discarded.
	Group string
	// ID is this member's ID, its memberlist node name.
	ID string
	// Name is this member's host name, for display.
	Name string
	// Listen is the address of the group's listener: an IP literal and a port.
	Listen string
	// Advertise, when set, is the address peers use to reach this member: an IP literal and a port.
	Advertise string
	// Peers are the members to join and rejoin, as host or host:port; the port defaults to the Listen port.
	Peers []string
	// Key is the group key, KeySize bytes.
	Key []byte
	// FailureTimeout bounds the time this member takes to declare a silent member failed.
	FailureTimeout time.Duration
	// Logger receives memberlist's messages, rate limited.
	Logger *logger.Logger
	// NewTransport, when set, creates the transport instead of binding Listen. Tests use it to inject faults.
	NewTransport func() (memberlist.NodeAwareTransport, error)

	// forgetAfter, when set, replaces how long a departed member stays in the view; tests shorten it.
	forgetAfter time.Duration
	// lookup, when set, resolves peer entries instead of DNS; tests use it to name peers.
	lookup func(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error)
}

// Validate checks the configuration without touching the network.
func (c Config) Validate() error {
	if err := checkID(c.ID); err != nil {
		return fmt.Errorf("member ID: %w", err)
	}
	if len(labelPrefix+c.Group) > memberlist.LabelMaxSize {
		return errors.New("group name is too long for the peer label")
	}
	if _, _, err := splitIPPort(c.Listen); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	if c.Advertise != "" {
		if _, _, err := splitIPPort(c.Advertise); err != nil {
			return fmt.Errorf("advertise: %w", err)
		}
	}
	for _, p := range c.Peers {
		if _, err := c.peerAddress(p); err != nil {
			return fmt.Errorf("peer %q: %w", p, err)
		}
	}
	if len(c.Key) != KeySize {
		return fmt.Errorf("key must be %d bytes", KeySize)
	}
	if c.FailureTimeout <= 0 {
		return errors.New("failure timeout must be positive")
	}
	return nil
}

// ProbeInterval is the memberlist probe interval the configuration maps to.
func (c Config) ProbeInterval() time.Duration {
	n := max(len(c.Peers)+1, 2)
	intervals := float64(probeWait(n)+1) + suspicionMult*max(1, math.Log10(float64(n)))
	return time.Duration(float64(c.FailureTimeout) / intervals)
}

// probeWait is the longest time, in probe intervals, between two probes of one member in a group of n members.
// memberlist probes one other member per interval in rounds over a shuffled list, so a member probed first in one
// round and last in the next waits 2n-3 intervals. A probe attempt also gives up after n checks, counting the
// reshuffle at the end of a round and every skip of this member's own entry. In a group of two, the reshuffle and one
// skip use them all, and in a group of three the reshuffle and a skip on each side of it, so that interval probes
// nobody.
func probeWait(n int) int {
	if n <= 3 {
		return 2*n - 2
	}
	return 2*n - 3
}

// peerAddress returns a peer entry as host:port, with the Listen port when the entry has none.
func (c Config) peerAddress(p string) (string, error) {
	if p == "" {
		return "", errors.New("empty address")
	}
	host, port, err := net.SplitHostPort(p)
	if err != nil {
		// No port, or an IPv6 literal without brackets.
		host, port = p, ""
		if ip := net.ParseIP(p); ip == nil && strings.Contains(p, ":") {
			return "", err
		}
	}
	if host == "" {
		return "", errors.New("empty host")
	}
	if port == "" {
		_, listenPort, err := splitIPPort(c.Listen)
		if err != nil {
			return "", err
		}
		port = strconv.Itoa(listenPort)
	} else if _, err := parsePort(port); err != nil {
		return "", err
	}
	// One spelling per address: the canonical form of an IP literal, a host name in lower case.
	if ip, err := netip.ParseAddr(host); err == nil {
		host = ip.Unmap().String()
	} else {
		host = strings.ToLower(host)
	}
	return net.JoinHostPort(host, port), nil
}

// MemberState is a member's membership as this member sees it.
type MemberState uint8

const (
	// Alive means the member answers.
	Alive MemberState = iota
	// Failed means the member stopped answering, or a configured peer matches no known member.
	Failed
	// Left means the member left the group.
	Left
)

func (s MemberState) String() string {
	switch s {
	case Alive:
		return "alive"
	case Failed:
		return "failed"
	case Left:
		return "left"
	default:
		return "unknown"
	}
}

// Peer is one other member as this member sees it.
type Peer struct {
	ID      string
	Name    string
	Address string
	State   MemberState
	// Advertised is what the member advertises: its decision.Member with the latest unit list this member holds
	// for it. Meaningful while the member is alive.
	Advertised decision.Member
	// Nodes maps a unit of Advertised.Units to the node its jobs report into, for the units whose node the member
	// knows; nil when it knows none.
	Nodes map[string]NodeID
	// UnitsCurrent reports whether the unit list held is the one its metadata announces.
	UnitsCurrent bool
	// Since is when the member entered its membership state or, while alive, its advertised state.
	Since time.Time
}

// View is the group as this member sees it.
type View struct {
	// Peers are the other members memberlist reported, sorted by ID.
	Peers []Peer
	// Entries are the configured peer entries, one per address, in configuration order.
	Entries []Entry
}

// Entry is a configured peer entry and the members at its addresses.
type Entry struct {
	// Entry is the entry as configured: its first spelling when several name one address.
	Entry string
	// LookedUp reports whether a lookup of the entry completed, successfully or not; until then it matches nothing.
	LookedUp bool
	// Self reports whether the entry names an address of this member.
	Self bool
	// Members are the IDs of the known members, in any state, at the entry's addresses, sorted.
	Members []string
}

// Unreached returns the configured peer entries that match no known member and name no address of this member,
// sorted.
func (v View) Unreached() []string {
	var entries []string
	for _, e := range v.Entries {
		if !e.Self && len(e.Members) == 0 {
			entries = append(entries, e.Entry)
		}
	}
	slices.Sort(entries)
	return entries
}

// Membership is this member's connection to its group. Create it with New, then Start it; Stop ends it.
type Membership struct {
	cfg     Config
	log     *logger.Logger
	now     func() time.Time
	changes chan struct{}

	mu        sync.Mutex
	ml        *memberlist.Memberlist
	meta      []byte
	units     []byte
	digest    uint64
	records   map[string]*record
	lists     map[string]heldList
	resolved  map[string][]string // configured entry -> ip:port addresses, once a lookup of it completed
	self      map[string]bool     // ip:port addresses of this member
	address   string              // the address this member advertises
	stopped   bool
	publishCh chan struct{}
	sendCh    chan struct{}
	cancel    context.CancelFunc
}

type record struct {
	id      string
	name    string
	address string
	state   MemberState
	meta    Meta
	since   time.Time
	// leaving is set by the member's leaving notice, so its departure shows as left rather than failed.
	leaving bool
}

type heldList struct {
	units  []decision.HeldUnit
	nodes  map[string]NodeID
	digest uint64
}

// New returns a membership that has not touched the network yet.
func New(cfg Config) (*Membership, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	// Entries that name one address, in any spelling, are one peer, joined and listed once by the first spelling.
	var peers []string
	seen := make(map[string]bool)
	for _, entry := range cfg.Peers {
		key := entry
		if addr, err := cfg.peerAddress(entry); err == nil {
			key = addr
		}
		if !seen[key] {
			seen[key] = true
			peers = append(peers, entry)
		}
	}
	cfg.Peers = peers
	m := &Membership{
		cfg:       cfg,
		log:       cfg.Logger,
		now:       time.Now,
		changes:   make(chan struct{}, 1),
		records:   make(map[string]*record),
		lists:     make(map[string]heldList),
		resolved:  make(map[string][]string),
		publishCh: make(chan struct{}, 1),
		sendCh:    make(chan struct{}, 1),
	}
	if m.log == nil {
		m.log = logger.New()
	}
	// A member starts pending with no units until its runtime advertises.
	if err := m.setLocal(decision.Member{
		ID:    cfg.ID,
		State: decision.StatePending,
	}, nil); err != nil {
		return nil, err
	}
	return m, nil
}

// Changes signals that the view may have changed. It never closes.
func (m *Membership) Changes() <-chan struct{} {
	return m.changes
}

// Start opens the listener and starts joining the configured peers in the background. It returns an error when the
// listener cannot be opened; the caller retries.
func (m *Membership) Start() error {
	conf, err := m.memberlistConfig()
	if err != nil {
		return err
	}
	ml, err := memberlist.Create(conf)
	if err != nil {
		return fmt.Errorf("open the peer listener on %s: %w", m.cfg.Listen, err)
	}
	// memberlist calls the delegates holding its node lock, and they take mu, so its node is read before mu.
	local := ml.LocalNode()
	ctx, cancel := context.WithCancel(context.Background())
	m.mu.Lock()
	m.ml = ml
	m.cancel = cancel
	m.self = selfAddresses(local, m.cfg.Listen)
	m.address = net.JoinHostPort(local.Addr.String(), strconv.Itoa(int(local.Port)))
	m.mu.Unlock()

	go m.rejoinLoop(ctx)
	go m.publishLoop(ctx)
	return nil
}

// Address returns the address this member advertises to its peers, or empty before the listener runs. With a
// wildcard listen address and no advertise address, memberlist chooses it among the host's private addresses.
func (m *Membership) Address() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return ""
	}
	return m.address
}

// Stop ends the membership. A graceful stop first tells the peers that this member leaves, for at most a second.
// Stop does not wait for a join or send in progress: it fails once the listener is shut down, or within one network
// timeout, and its goroutine then exits. Stop is safe to call more than once and without Start.
func (m *Membership) Stop(graceful bool) {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.stopped = true
	ml, cancel := m.ml, m.cancel
	m.mu.Unlock()
	if ml == nil {
		return
	}
	cancel()
	if graceful {
		m.sendLeaving(ml)
		if err := ml.Leave(leaveTimeout); err != nil {
			m.log.Debugf("leave group: %v", err)
		}
	}
	if err := ml.Shutdown(); err != nil {
		m.log.Debugf("shut down peer listener: %v", err)
	}
}

// Advertise sets what this member advertises: its state, epoch and units, with the node of each unit whose node is
// known. Peers receive it in the background.
func (m *Membership) Advertise(self decision.Member, nodes map[string]NodeID) error {
	m.mu.Lock()
	prevMeta, prevUnits := m.meta, m.units
	err := m.setLocal(self, nodes)
	metaChanged := string(prevMeta) != string(m.meta)
	unitsChanged := string(prevUnits) != string(m.units)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if metaChanged {
		notify(m.publishCh)
	}
	if unitsChanged {
		notify(m.sendCh)
	}
	return nil
}

// setLocal encodes this member's advertisement. The caller holds mu, or is New.
func (m *Membership) setLocal(self decision.Member, nodes map[string]NodeID) error {
	units, count, digest, err := EncodeUnitList(UnitList{
		Member: m.cfg.ID,
		Units:  self.Units,
		Nodes:  nodes,
	})
	if err != nil {
		return err
	}
	meta, err := EncodeMeta(Meta{
		State:      self.State,
		Epoch:      self.Epoch,
		UnitCount:  count,
		UnitDigest: digest,
		Name:       m.cfg.Name,
	})
	if err != nil {
		return err
	}
	m.meta, m.units, m.digest = meta, units, digest
	return nil
}

// View returns the group as this member sees it now.
func (m *Membership) View() View {
	m.mu.Lock()
	defer m.mu.Unlock()
	var v View
	known := make(map[string][]string) // address -> IDs of the members at it
	for _, r := range m.records {
		known[r.address] = append(known[r.address], r.id)
		p := Peer{
			ID:      r.id,
			Name:    r.meta.Name,
			Address: r.address,
			State:   r.state,
			Since:   r.since,
			Advertised: decision.Member{
				ID:    r.id,
				State: r.meta.State,
				Epoch: r.meta.Epoch,
			},
		}
		if l, ok := m.lists[r.id]; ok {
			p.Advertised.Units = slices.Clone(l.units)
			p.Nodes = maps.Clone(l.nodes)
			p.UnitsCurrent = l.digest == r.meta.UnitDigest
		} else {
			p.UnitsCurrent = r.meta.UnitCount == 0
		}
		v.Peers = append(v.Peers, p)
	}
	slices.SortFunc(v.Peers, func(a, b Peer) int { return strings.Compare(a.ID, b.ID) })
	for _, entry := range m.cfg.Peers {
		addrs, lookedUp := m.resolved[entry]
		e := Entry{
			Entry:    entry,
			LookedUp: lookedUp,
		}
		for _, a := range addrs {
			e.Self = e.Self || m.self[a]
			e.Members = append(e.Members, known[a]...)
		}
		slices.Sort(e.Members)
		e.Members = slices.Compact(e.Members)
		v.Entries = append(v.Entries, e)
	}
	return v
}

func (m *Membership) memberlistConfig() (*memberlist.Config, error) {
	bindIP, bindPort, err := splitIPPort(m.cfg.Listen)
	if err != nil {
		return nil, err
	}
	conf := memberlist.DefaultLANConfig()
	conf.Name = m.cfg.ID
	conf.Label = labelPrefix + m.cfg.Group
	conf.BindAddr = bindIP.String()
	conf.BindPort = bindPort
	conf.AdvertisePort = bindPort
	if m.cfg.Advertise != "" {
		ip, port, err := splitIPPort(m.cfg.Advertise)
		if err != nil {
			return nil, err
		}
		conf.AdvertiseAddr = ip.String()
		conf.AdvertisePort = port
	}
	conf.SecretKey = slices.Clone(m.cfg.Key)
	conf.GossipVerifyIncoming = true
	conf.GossipVerifyOutgoing = true

	probe := m.cfg.ProbeInterval()
	conf.ProbeInterval = probe
	conf.ProbeTimeout = probe / 2
	conf.SuspicionMult = suspicionMult
	conf.SuspicionMaxTimeoutMult = 1
	conf.AwarenessMaxMultiplier = 1
	conf.GossipInterval = min(maxGossipInterval, probe/4)
	conf.TCPTimeout = m.cfg.FailureTimeout
	conf.PushPullInterval = pushPullInterval
	conf.GossipToTheDeadTime = gossipToTheDeadTime
	// A failed member may come back from another address, for example after an address change.
	conf.DeadNodeReclaimTime = m.cfg.FailureTimeout

	d := &delegate{m: m}
	conf.Delegate = d
	conf.Events = d
	conf.Alive = d
	conf.Conflict = d
	conf.Logger = log.New(&logBridge{log: m.log}, "", 0)
	if m.cfg.NewTransport != nil {
		t, err := m.cfg.NewTransport()
		if err != nil {
			return nil, fmt.Errorf("create the peer transport: %w", err)
		}
		conf.Transport = t
	}
	return conf, nil
}

// rejoinLoop joins every configured peer that is not a known alive member, at start and then once per failure
// timeout. memberlist itself stops contacting a failed member after a while, so this loop is what heals a
// partition. Each round also forgets the members that departed long enough ago.
func (m *Membership) rejoinLoop(ctx context.Context) {
	ticker := time.NewTicker(m.cfg.FailureTimeout)
	defer ticker.Stop()
	for {
		m.forgetDeparted()
		m.rejoin(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// rejoin joins every configured peer that is not alive, every peer and every address of it at once, so a round lasts
// at most three failure timeouts however many peers do not answer: looking up a name, connecting and exchanging
// state each take at most one.
func (m *Membership) rejoin(ctx context.Context) {
	var wg sync.WaitGroup
	for _, entry := range m.cfg.Peers {
		wg.Go(func() { m.rejoinPeer(ctx, entry) })
	}
	wg.Wait()
}

func (m *Membership) rejoinPeer(ctx context.Context, entry string) {
	if ctx.Err() != nil {
		return
	}
	addr, err := m.cfg.peerAddress(entry)
	if err != nil {
		return
	}
	lookup := m.cfg.lookup
	if lookup == nil {
		lookup = resolve
	}
	addrs, err := lookup(ctx, addr, m.cfg.FailureTimeout)
	if err != nil {
		m.log.Limit("ha-peer-resolve:"+entry, 1, logLimitWindow).Warningf("resolve peer %s: %v", entry, err)
		m.mu.Lock()
		// A failed first lookup still completes the entry's lookup: it matches nothing until one succeeds. A failed
		// later lookup keeps the previous addresses.
		if _, ok := m.resolved[entry]; !ok {
			m.resolved[entry] = nil
		}
		m.mu.Unlock()
		notify(m.changes)
		return
	}
	m.mu.Lock()
	prev, lookedUp := m.resolved[entry]
	changed := !lookedUp || !slices.Equal(prev, addrs)
	m.resolved[entry] = addrs
	// Each address on its own: a name of several members, this one included, still joins the others.
	targets := slices.DeleteFunc(slices.Clone(addrs), func(a string) bool {
		return m.self[a] || m.aliveAt(a)
	})
	ml := m.ml
	m.mu.Unlock()
	if len(targets) == 0 {
		// The view of the entry changes with its addresses even when no join follows: they may be this member's
		// own or those of a member already alive.
		if changed {
			notify(m.changes)
		}
		return
	}
	// Join the addresses all at once: given the name, memberlist would look it up again, without a timeout, and try
	// its addresses one after another.
	var wg sync.WaitGroup
	for _, a := range targets {
		wg.Go(func() {
			if _, err := ml.Join([]string{a}); err != nil {
				m.log.Limit("ha-peer-join:"+a, 1, logLimitWindow).Debugf("join peer %s at %s: %v", entry, a, err)
			}
		})
	}
	wg.Wait()
	notify(m.changes)
}

// forgetDeparted drops the members that failed or left longer ago than memberlist keeps a dead node
// (GossipToTheDeadTime), so the view holds the members memberlist knows: a departed member nobody configured leaves
// the view, and a configured peer is shown by its address as failed. It runs between rejoin rounds, so a departed
// member is listed longer by up to three failure timeouts.
func (m *Membership) forgetDeparted() {
	after := m.cfg.forgetAfter
	if after == 0 {
		after = gossipToTheDeadTime
	}
	now := m.now()
	m.mu.Lock()
	var forgot bool
	for id, r := range m.records {
		if r.state != Alive && now.Sub(r.since) >= after {
			delete(m.records, id)
			delete(m.lists, id)
			forgot = true
		}
	}
	m.mu.Unlock()
	if forgot {
		notify(m.changes)
	}
}

// aliveAt reports whether an alive member has the address. The caller holds mu.
func (m *Membership) aliveAt(addr string) bool {
	for _, r := range m.records {
		if r.address == addr && r.state == Alive {
			return true
		}
	}
	return false
}

// publishLoop broadcasts metadata changes and sends the unit list to the alive peers when it changes or a member
// becomes alive. Each send carries the latest list.
func (m *Membership) publishLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.publishCh:
			m.mu.Lock()
			ml := m.ml
			m.mu.Unlock()
			// The broadcast stays queued after the wait ends; the wait only bounds how long this loop blocks.
			if err := ml.UpdateNode(leaveTimeout); err != nil {
				m.log.Debugf("broadcast local state: %v", err)
			}
		case <-m.sendCh:
			m.sendUnits(ctx)
		}
	}
}

// sendLeaving tells the alive members that this member leaves. memberlist reports a graceful leave and a failure
// alike, so this notice is what tells them apart. It is best effort: if it is lost, peers show this member failed.
func (m *Membership) sendLeaving(ml *memberlist.Memberlist) {
	msg, err := EncodeLeaving(m.cfg.ID)
	if err != nil {
		return
	}
	for _, n := range m.aliveNodes() {
		if err := ml.SendBestEffort(n, msg); err != nil {
			m.log.Debugf("send leaving notice to %s: %v", n.Name, err)
		}
	}
}

// aliveNodes returns the alive members as memberlist nodes.
func (m *Membership) aliveNodes() []*memberlist.Node {
	m.mu.Lock()
	defer m.mu.Unlock()
	var nodes []*memberlist.Node
	for _, r := range m.records {
		if r.state != Alive {
			continue
		}
		host, port, err := net.SplitHostPort(r.address)
		if err != nil {
			continue
		}
		p, err := parsePort(port)
		if err != nil {
			continue
		}
		nodes = append(nodes, &memberlist.Node{
			Name: r.id,
			Addr: net.ParseIP(host),
			Port: uint16(p),
		})
	}
	return nodes
}

func (m *Membership) sendUnits(ctx context.Context) {
	m.mu.Lock()
	ml, units := m.ml, m.units
	m.mu.Unlock()
	for _, n := range m.aliveNodes() {
		if ctx.Err() != nil {
			return
		}
		if err := ml.SendReliable(n, units); err != nil {
			m.log.Debugf("send units to %s: %v", n.Name, err)
		}
	}
}

// delegate receives memberlist's callbacks. memberlist calls some of them under its own locks, so they never block.
type delegate struct {
	m *Membership
}

func (d *delegate) NodeMeta(limit int) []byte {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	if len(d.m.meta) > limit {
		// Unreachable: MaxMetaSize is below memberlist's limit.
		return nil
	}
	return slices.Clone(d.m.meta)
}

func (d *delegate) NotifyMsg(b []byte) {
	switch messageKind(b) {
	case kindLeaving:
		d.m.receiveLeaving(b)
	default:
		d.m.receiveUnits(b)
	}
}

func (d *delegate) GetBroadcasts(int, int) [][]byte { return nil }

func (d *delegate) LocalState(bool) []byte {
	d.m.mu.Lock()
	defer d.m.mu.Unlock()
	return slices.Clone(d.m.units)
}

func (d *delegate) MergeRemoteState(b []byte, _ bool) { d.m.receiveUnits(b) }

func (d *delegate) NotifyJoin(n *memberlist.Node)   { d.m.nodeAlive(n) }
func (d *delegate) NotifyUpdate(n *memberlist.Node) { d.m.nodeAlive(n) }

func (d *delegate) NotifyLeave(n *memberlist.Node) {
	m := d.m
	if n.Name == m.cfg.ID {
		return
	}
	m.mu.Lock()
	if r, ok := m.records[n.Name]; ok {
		state := Failed
		if r.leaving {
			state = Left
		}
		if r.state != state {
			r.state = state
			r.since = m.now()
		}
	}
	m.mu.Unlock()
	notify(m.changes)
}

// NotifyAlive admits a member only when its ID and metadata are valid, so the view never holds a member whose
// advertisement cannot be decoded.
func (d *delegate) NotifyAlive(n *memberlist.Node) error {
	if n.Name == d.m.cfg.ID {
		return nil
	}
	if err := checkID(n.Name); err != nil {
		err = fmt.Errorf("member ID: %w", err)
		d.m.log.Limit("ha-peer-refused", 1, logLimitWindow).Warningf("refused a member at %s: %v", n.Address(), err)
		return err
	}
	if _, err := DecodeMeta(n.Meta); err != nil {
		d.m.log.Limit("ha-peer-refused", 1, logLimitWindow).Warningf("refused member %s at %s: %v",
			n.Name, n.Address(), err)
		return err
	}
	return nil
}

func (d *delegate) NotifyConflict(existing, other *memberlist.Node) {
	d.m.log.Limit("ha-peer-conflict:"+existing.Name, 1, logLimitWindow).Warningf(
		"member ID %s is used by %s and %s; each member needs its own Agent ID", existing.Name, existing.Address(),
		other.Address())
}

func (m *Membership) nodeAlive(n *memberlist.Node) {
	if n.Name == m.cfg.ID {
		return
	}
	meta, err := DecodeMeta(n.Meta)
	if err != nil {
		// NotifyAlive refused it already; a node memberlist knows from before keeps its last advertisement.
		return
	}
	addr := net.JoinHostPort(n.Addr.String(), strconv.Itoa(int(n.Port)))
	m.mu.Lock()
	r, ok := m.records[n.Name]
	if !ok {
		r = &record{id: n.Name}
		m.records[n.Name] = r
	}
	becameAlive := !ok || r.state != Alive
	if becameAlive || r.meta.State != meta.State {
		r.since = m.now()
	}
	r.state, r.meta, r.address, r.leaving = Alive, meta, addr, false
	// A departed member whose address another member now uses is gone for good.
	for id, other := range m.records {
		if id != n.Name && other.address == addr && other.state != Alive {
			delete(m.records, id)
			delete(m.lists, id)
		}
	}
	m.mu.Unlock()
	if becameAlive {
		// A member found through gossip has not exchanged state with this member yet.
		notify(m.sendCh)
	}
	notify(m.changes)
}

// receiveLeaving marks a known member as leaving. A notice that arrives after memberlist reported the member
// failed turns it left.
func (m *Membership) receiveLeaving(b []byte) {
	member, err := DecodeLeaving(b)
	if err != nil {
		m.log.Limit("ha-peer-leaving", 1, logLimitWindow).Warningf("refused a leaving notice: %v", err)
		return
	}
	m.mu.Lock()
	r, ok := m.records[member]
	changed := ok && r.state == Failed
	if ok {
		r.leaving = true
	}
	if changed {
		r.state = Left
		r.since = m.now()
	}
	m.mu.Unlock()
	if changed {
		notify(m.changes)
	}
}

// receiveUnits stores a member's unit list. It keeps lists only of known members.
func (m *Membership) receiveUnits(b []byte) {
	if len(b) == 0 {
		return
	}
	l, digest, err := DecodeUnitList(b)
	if err != nil {
		m.log.Limit("ha-peer-units", 1, logLimitWindow).Warningf("refused a unit list: %v", err)
		return
	}
	if l.Member == m.cfg.ID {
		return
	}
	m.mu.Lock()
	_, known := m.records[l.Member]
	if known {
		m.lists[l.Member] = heldList{
			units:  l.Units,
			nodes:  l.Nodes,
			digest: digest,
		}
	}
	m.mu.Unlock()
	if known {
		notify(m.changes)
	}
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// selfAddresses returns the ip:port addresses that reach this member: its advertised address and, for a wildcard
// listener, every local interface address on its port.
func selfAddresses(local *memberlist.Node, listen string) map[string]bool {
	self := make(map[string]bool)
	port := strconv.Itoa(int(local.Port))
	self[net.JoinHostPort(local.Addr.String(), port)] = true
	ip, listenPort, err := splitIPPort(listen)
	if err != nil {
		return self
	}
	lp := strconv.Itoa(listenPort)
	if !ip.IsUnspecified() {
		self[net.JoinHostPort(ip.String(), lp)] = true
		return self
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return self
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			self[net.JoinHostPort(n.IP.String(), lp)] = true
		}
	}
	return self
}

func resolve(ctx context.Context, hostPort string, timeout time.Duration) ([]string, error) {
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); ip != nil {
		return []string{net.JoinHostPort(ip.String(), port)}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		addrs = append(addrs, net.JoinHostPort(ip.String(), port))
	}
	return addrs, nil
}

func splitIPPort(s string) (net.IP, int, error) {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return nil, 0, err
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil, 0, fmt.Errorf("%q is not an IP address", host)
	}
	p, err := parsePort(port)
	if err != nil {
		return nil, 0, err
	}
	return ip, p, nil
}

// parsePort accepts only the canonical decimal form, so one port has one spelling: the process registry of
// listener ports compares them as text.
func parsePort(s string) (int, error) {
	p, err := strconv.Atoi(s)
	if err != nil || p < 1 || p > 65535 || strconv.Itoa(p) != s {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return p, nil
}
