// SPDX-License-Identifier: GPL-3.0-or-later

// Package peer connects the members of one high availability group over hashicorp/memberlist: it finds the
// configured peers, detects failure, carries what each member advertises, and reports the view to the group runtime.
// See ../../ARCHITECTURE.md for the wire, security and timing rules.
package peer

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// Membership is this member's connection to its group. Create it with New, then Start it; Stop ends it.
type Membership struct {
	cfg     Config
	log     *logger.Logger
	now     func() time.Time
	changes chan struct{}

	mu    sync.Mutex
	ml    *memberlist.Memberlist
	meta  []byte
	units []byte
	// incarnation identifies this runtime in its unit lists; sequence counts the lists it made.
	incarnation  uint64
	sequence     uint64
	records      map[string]*record
	unitLists    map[string]receivedUnits
	resolved     map[string][]string      // configured entry -> ip:port addresses, once a lookup of it completed
	aliases      map[string]*addressAlias // alternate join address -> pending verification or verified member
	admissions   uint64
	self         map[string]bool // ip:port addresses of this member
	address      string          // the address this member advertises
	stopped      bool
	metaChanged  chan struct{}
	unitsChanged chan struct{}
	cancel       context.CancelFunc
}

type record struct {
	id        string
	admission uint64
	address   string
	state     MemberState
	meta      meta
	since     time.Time
	// leaving is set by the member's leaving notice, so its departure shows as left rather than failed.
	leaving bool
	// A restarting member can ask for proof before memberlist reports it alive again.
	identityRequest *identityMessage
}

// receivedUnits is the newest unit list received from a member, kept also before the member is known: a list that
// arrives before memberlist reports its sender is newer than the one the join's state exchange carries.
type receivedUnits struct {
	incarnation uint64
	sequence    uint64
	units       []decision.AdvertisedUnit
	nodes       map[string]NodeID
	// at is when the list arrived, to forget the list of a member that never becomes known.
	at time.Time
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
		unitLists: make(map[string]receivedUnits),
		resolved:  make(map[string][]string),
		aliases:   make(map[string]*addressAlias),
		// A new runtime is a new incarnation: its lists count from 1 again and replace the previous runtime's.
		incarnation:  rand.Uint64(),
		metaChanged:  make(chan struct{}, 1),
		unitsChanged: make(chan struct{}, 1),
	}
	if m.log == nil {
		m.log = logger.New()
	}
	// A member starts pending with no units until its runtime advertises.
	if err := m.encodeLocal(decision.Member{
		ID:   cfg.ID,
		Role: decision.RolePending,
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
	go m.broadcastLoop(ctx)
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

// Advertise sets what this member advertises: its role, epoch and units, with the node of each unit whose node is
// known. Peers receive it in the background.
func (m *Membership) Advertise(self decision.Member, nodes map[string]NodeID) error {
	m.mu.Lock()
	prevMeta, prevUnits := m.meta, m.units
	err := m.encodeLocal(self, nodes)
	metaChanged := string(prevMeta) != string(m.meta)
	unitsChanged := string(prevUnits) != string(m.units)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if metaChanged {
		notify(m.metaChanged)
	}
	if unitsChanged {
		notify(m.unitsChanged)
	}
	return nil
}

// encodeLocal encodes this member's advertisement. A unit list that differs from the last one takes the next
// sequence. The caller holds mu, or is New.
func (m *Membership) encodeLocal(self decision.Member, nodes map[string]NodeID) error {
	list := unitList{
		Member:      m.cfg.ID,
		Incarnation: m.incarnation,
		Sequence:    m.sequence,
		Units:       self.Units,
		Nodes:       nodes,
	}
	units, err := encodeUnitList(list)
	if err != nil {
		return err
	}
	if !bytes.Equal(units, m.units) {
		list.Sequence++
		if units, err = encodeUnitList(list); err != nil {
			return err
		}
	}
	meta, err := encodeMeta(meta{
		Role:  self.Role,
		Epoch: self.Epoch,
		Name:  m.cfg.Name,
	})
	if err != nil {
		return err
	}
	m.meta, m.units, m.sequence = meta, units, list.Sequence
	return nil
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

	probe := m.cfg.probeInterval()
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

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
