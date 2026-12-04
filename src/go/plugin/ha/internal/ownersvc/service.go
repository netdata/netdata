// SPDX-License-Identifier: GPL-3.0-or-later

// Package ownersvc serves the collection-ownership contract (package ownership) for every high availability group
// of the process. It keeps the local consumers' leases, routes each unit to its group, and answers from the latest
// decision each group's runtime publishes. A group runtime registers while it runs; the leases belong to the service
// and outlive a runtime replacement.
package ownersvc

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

// Timing of the service.
const (
	// undecidedGrace is how long a group the service cannot route to yet is answered PENDING: an unknown group after
	// the process starts, because neither the framework nor the Agent signals that the initial configuration is
	// applied (the Agent replays saved configurations with no end marker); and a group whose runtime stopped,
	// because a configuration change replaces the runtime. It is shorter than the consumer's no-answer grace, so a
	// unit of a group that does not exist is collected no later than a unit whose provider is absent.
	undecidedGrace = 30 * time.Second
	// answerWait bounds how long a request that changes a group's unit list waits for the group's next decision, so
	// a new unit is answered at once instead of at the consumer's next renewal. It is well under the consumer's call
	// timeout.
	answerWait = time.Second
	// serveRetry is how long the service waits before it opens again an endpoint it could not create or that stopped.
	serveRetry = 5 * time.Second
)

// Endpoint locates and authenticates the local endpoint (package netipcenv). Err, when set, means the endpoint
// cannot be served, for example because the Agent's invocation ID is not available.
type Endpoint struct {
	RunDir    string
	AuthToken uint64
	Err       error
}

// NodeID is the node a unit's jobs report into.
type NodeID [16]byte

// Service serves collection ownership for the groups of one process. It is safe for concurrent use.
type Service struct {
	endpoint Endpoint
	log      *logger.Logger
	now      func() time.Time
	instance uint64
	lease    time.Duration
	renew    time.Duration
	start    time.Time
	// newServer creates the endpoint's server; tests replace it.
	newServer func(Endpoint, ownership.Provider, *logger.Logger) server

	mu        sync.Mutex
	holders   map[holderKey]*holder
	groups    map[string]*groupState
	nextToken uint64
	wanted    chan struct{} // closed by the first registration: the endpoint is served from then on
	listening chan struct{} // closed once the endpoint first accepts connections
}

type server interface {
	Run() error
	Stop()
	Listening() <-chan struct{}
}

// holderKey names one lease holder: a consumer, the group as the consumer spells it, and the unit.
type holderKey struct {
	consumer uint64
	spelling string
	unit     string
}

type holder struct {
	// group is the group the spelling resolved to at the latest renewal.
	group   string
	module  string
	job     string
	node    NodeID
	renewed time.Time
	expires time.Time
}

// groupState is what the service knows of one group: its running runtime, if any, and the answers it published.
type groupState struct {
	token  uint64 // of the running runtime's registration; 0 when none runs
	notify func()
	// stopped is when the last runtime stopped; zero while one runs or before any ran.
	stopped time.Time
	// count is the number of live holders per unit; its keys are the group's units on this member.
	count map[string]int
	// version counts changes of the group's unit list and nodes; published is the version the runtime last decided
	// with, and answers are its answers then.
	version   uint64
	published uint64
	answers   map[string]ownership.Status
	// decided is closed and replaced at every publication and at the runtime's stop, so requests can wait for the
	// next decision.
	decided chan struct{}
}

// New returns a service that serves endpoint once a group registers.
func New(endpoint Endpoint, log *logger.Logger) *Service {
	if log == nil {
		log = logger.New()
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &Service{
		endpoint:  endpoint,
		log:       log,
		now:       time.Now,
		instance:  binary.LittleEndian.Uint64(b[:]) | 1,
		lease:     ownership.DefaultLease,
		renew:     ownership.DefaultRenew,
		start:     time.Now(),
		newServer: newOwnershipServer,
		holders:   make(map[holderKey]*holder),
		groups:    make(map[string]*groupState),
		wanted:    make(chan struct{}),
		listening: make(chan struct{}),
	}
}

func newOwnershipServer(e Endpoint, p ownership.Provider, log *logger.Logger) server {
	return ownership.NewServer(e.RunDir, e.AuthToken, p, log)
}

// Listening is closed once the endpoint first accepts connections.
func (s *Service) Listening() <-chan struct{} { return s.listening }

// Run serves the endpoint from the first group registration until ctx ends, so a process where no group ever runs
// opens no endpoint. An endpoint that cannot be created or stops is opened again; Run never fails the process.
func (s *Service) Run(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-s.wanted:
	}
	if s.endpoint.Err != nil {
		s.log.Errorf("collection ownership is not served: %v", s.endpoint.Err)
		return
	}
	var listened sync.Once
	for {
		err := s.serve(ctx, func() { listened.Do(func() { close(s.listening) }) })
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("the endpoint stopped")
		}
		s.log.Limit("ha-ownership-serve", 1, time.Minute).Errorf("serving collection ownership: %v", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(serveRetry):
		}
	}
}

// serve runs one server until ctx ends or the server stops, sweeping departed leases meanwhile.
func (s *Service) serve(ctx context.Context, onListening func()) error {
	srv := s.newServer(s.endpoint, s, s.log)
	done := make(chan error, 1)
	go func() { done <- srv.Run() }()
	sweep := time.NewTicker(s.lease)
	defer sweep.Stop()
	listening := srv.Listening()
	for {
		select {
		case <-ctx.Done():
			srv.Stop()
			<-done
			return nil
		case err := <-done:
			return err
		case <-listening:
			listening = nil
			onListening()
			s.log.Infof("serving collection ownership in '%s'", s.endpoint.RunDir)
		case <-sweep.C:
			s.sweep()
		}
	}
}

// sweep drops expired holders of groups whose runtime does not run, so leases of departed groups and consumers do
// not accumulate, and forgets groups left with nothing. A running group's runtime expires its own holders when it
// reads its units.
func (s *Service) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for key, h := range s.holders {
		if s.groups[h.group].token == 0 && !now.Before(h.expires) {
			s.dropLocked(key, h)
		}
	}
	for name, g := range s.groups {
		if g.token == 0 && len(g.count) == 0 && !s.recentlyStopped(g, now) {
			delete(s.groups, name)
		}
	}
}

// Register adds a running runtime of group, replacing an earlier one. notify is called, from a request's
// goroutine, when the group's unit list or nodes change; it must not block. The runtime then reads its units,
// decides and publishes. A replaced registration's calls leave its successor in place.
func (s *Service) Register(group string, notify func()) *Registration {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextToken++
	g := s.groupLocked(group)
	g.token = s.nextToken
	g.notify = notify
	g.stopped = time.Time{}
	select {
	case <-s.wanted:
	default:
		close(s.wanted)
	}
	return &Registration{svc: s, group: group, token: s.nextToken}
}

func (s *Service) groupLocked(name string) *groupState {
	g := s.groups[name]
	if g == nil {
		g = &groupState{
			count:   make(map[string]int),
			answers: make(map[string]ownership.Status),
			decided: make(chan struct{}),
		}
		s.groups[name] = g
	}
	return g
}

func (s *Service) recentlyStopped(g *groupState, now time.Time) bool {
	return !g.stopped.IsZero() && now.Sub(g.stopped) < undecidedGrace
}

// Registration is one running runtime's entry in the service.
type Registration struct {
	svc   *Service
	group string
	token uint64
	once  sync.Once
}

// Unit is one unit of the group on this member, as its local consumers hold it.
type Unit struct {
	ID string
	// Consumers is the number of live lease holders: consumers and group spellings.
	Consumers int
	// Module and Job label the unit's job, from the latest renewal.
	Module string
	Job    string
	// Node is the node of the latest renewal that reported one; zero while none did.
	Node NodeID
}

// Units is the group's unit list on this member at one moment.
type Units struct {
	// Version identifies the list; the runtime publishes its answers with it.
	Version uint64
	// Units is sorted by ID.
	Units []Unit
	// NextExpiry is when the earliest live lease ends unless renewed; zero without leases.
	NextExpiry time.Time
}

// IDs returns the unit identifiers.
func (u Units) IDs() []string {
	ids := make([]string, len(u.Units))
	for i, unit := range u.Units {
		ids[i] = unit.ID
	}
	return ids
}

// Units expires the group's ended leases and returns its unit list at now.
func (r *Registration) Units(now time.Time) Units {
	s := r.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	type acc struct {
		unit              Unit
		labeled, noded    time.Time
		hasLabel, hasNode bool
	}
	units := make(map[string]*acc)
	var next time.Time
	for key, h := range s.holders {
		if h.group != r.group {
			continue
		}
		if !now.Before(h.expires) {
			s.dropLocked(key, h)
			continue
		}
		if next.IsZero() || h.expires.Before(next) {
			next = h.expires
		}
		a := units[key.unit]
		if a == nil {
			a = &acc{unit: Unit{ID: key.unit}}
			units[key.unit] = a
		}
		a.unit.Consumers++
		// The latest renewal labels the unit; of equal renewals the smaller value wins, so the result does not
		// depend on map order.
		label := h.module + "\x00" + h.job
		if !a.hasLabel || h.renewed.After(a.labeled) ||
			(h.renewed.Equal(a.labeled) && label < a.unit.Module+"\x00"+a.unit.Job) {
			a.hasLabel, a.labeled = true, h.renewed
			a.unit.Module, a.unit.Job = h.module, h.job
		}
		if h.node != (NodeID{}) && (!a.hasNode || h.renewed.After(a.noded) ||
			(h.renewed.Equal(a.noded) && string(h.node[:]) < string(a.unit.Node[:]))) {
			a.hasNode, a.noded = true, h.renewed
			a.unit.Node = h.node
		}
	}
	out := Units{
		Version:    s.groupLocked(r.group).version,
		NextExpiry: next,
		Units:      make([]Unit, 0, len(units)),
	}
	for _, id := range slices.Sorted(maps.Keys(units)) {
		out.Units = append(out.Units, units[id].unit)
	}
	return out
}

// Publish records the runtime's answers for the unit list of version. Every local consumer of a unit gets the same
// answer until the next publication; a unit without an answer is answered PENDING. The service keeps answers.
func (r *Registration) Publish(version uint64, answers map[string]ownership.Status) {
	s := r.svc
	s.mu.Lock()
	defer s.mu.Unlock()
	g := s.groups[r.group]
	if g == nil || g.token != r.token {
		return
	}
	g.published = max(g.published, version)
	g.answers = answers
	g.wake()
}

// Close removes the registration. Consumers of the group are answered PENDING for undecidedGrace, so a runtime
// replacement does not turn them to collect; the leases stay.
func (r *Registration) Close() {
	r.once.Do(func() {
		s := r.svc
		s.mu.Lock()
		defer s.mu.Unlock()
		g := s.groups[r.group]
		if g == nil || g.token != r.token {
			return
		}
		g.token = 0
		g.notify = nil
		g.stopped = s.now()
		g.answers = make(map[string]ownership.Status)
		g.wake()
	})
}

func (g *groupState) wake() {
	close(g.decided)
	g.decided = make(chan struct{})
}

// HandleOwnership implements ownership.Provider.
func (s *Service) HandleOwnership(req *ownership.Request) (ownership.Reply, bool) {
	statuses := make([]ownership.Status, len(req.Items))
	// routed holds the group of every renewal routed to one; its answer is read after the group decides.
	routed := make([]string, len(req.Items))
	// changed holds the version each changed group must decide with before this request is answered.
	changed := make(map[string]uint64)
	// expired holds the groups whose ended leases this request already dropped: a full group is scanned once per
	// request, however many of its items are over the limit.
	var expired map[string]bool

	s.mu.Lock()
	now := s.now()
	for i, item := range req.Items {
		key := holderKey{consumer: req.ConsumerID, spelling: item.Unit.Group, unit: item.Unit.ID}
		h := s.holders[key]
		if item.Release {
			if h != nil {
				s.dropAndMark(key, h, changed)
			}
			statuses[i] = ownership.StatusReleased
			continue
		}
		// The member's unit list goes to its peers, so a unit the list cannot carry is refused rather than held.
		if !ownership.ValidUnitID(item.Unit.ID) || peer.CheckUnitID(item.Unit.ID) != nil {
			statuses[i] = ownership.StatusInvalidUnit
			continue
		}
		group, status := s.resolveLocked(item.Unit.Group, now)
		if h != nil && h.group != group {
			// The spelling no longer routes to the holder's group: the empty spelling resolved anew, or the group
			// is gone.
			s.dropAndMark(key, h, changed)
			h = nil
		}
		if group == "" {
			statuses[i] = status
			continue
		}
		if g := s.groups[group]; h == nil && g.count[key.unit] == 0 && len(g.count) >= peer.MaxUnits {
			if !expired[group] {
				if expired == nil {
					expired = make(map[string]bool)
				}
				expired[group] = true
				s.expireLocked(group, now, changed)
			}
			if len(g.count) >= peer.MaxUnits {
				s.log.Limit("ha-ownership-limit:"+group, 1, time.Minute).Warningf(
					"group %s holds %d units, the most a group can: unit %s is refused", group, peer.MaxUnits, item.Unit.ID)
				statuses[i] = ownership.StatusInvalidUnit
				continue
			}
		}
		if s.renewLocked(key, h, group, item, now) {
			changed[group] = s.groups[group].version
		}
		routed[i] = group
	}
	notify := s.notifiersLocked(changed)
	s.mu.Unlock()

	for _, fn := range notify {
		fn()
	}
	s.awaitDecisions(changed)

	s.mu.Lock()
	for i, group := range routed {
		if group == "" {
			continue
		}
		statuses[i] = ownership.StatusPending
		if g := s.groups[group]; g != nil && g.token != 0 {
			if st, ok := g.answers[req.Items[i].Unit.ID]; ok {
				statuses[i] = st
			}
		}
	}
	s.mu.Unlock()

	return ownership.Reply{
		ProviderInstance: s.instance,
		Lease:            s.lease,
		Renew:            s.renew,
		Statuses:         statuses,
	}, true
}

// resolveLocked routes a group spelling. It returns the group, or empty with the answer for a unit that cannot be
// routed now: PENDING within undecidedGrace of the process start, NO_GROUP after. A group whose runtime stopped
// within undecidedGrace is routed, so its leases stay and its consumers are answered PENDING.
func (s *Service) resolveLocked(spelling string, now time.Time) (string, ownership.Status) {
	if spelling != "" {
		if g := s.groups[spelling]; g != nil && (g.token != 0 || s.recentlyStopped(g, now)) {
			return spelling, 0
		}
	} else {
		// The empty spelling names the only group: the only running one or, while none runs, the only one that
		// stopped recently.
		var running, stopped []string
		for name, g := range s.groups {
			switch {
			case g.token != 0:
				running = append(running, name)
			case s.recentlyStopped(g, now):
				stopped = append(stopped, name)
			}
		}
		switch {
		case len(running) == 1:
			return running[0], 0
		case len(running) > 1:
			return "", ownership.StatusNoGroup
		case len(stopped) == 1:
			return stopped[0], 0
		case len(stopped) > 1:
			return "", ownership.StatusNoGroup
		}
	}
	if now.Sub(s.start) < undecidedGrace {
		return "", ownership.StatusPending
	}
	return "", ownership.StatusNoGroup
}

// expireLocked drops the group's holders whose lease ended, which otherwise stay until its runtime reads its units.
// It scans every holder of the service.
func (s *Service) expireLocked(group string, now time.Time, changed map[string]uint64) {
	for key, h := range s.holders {
		if h.group == group && !now.Before(h.expires) {
			s.dropAndMark(key, h, changed)
		}
	}
}

// renewLocked starts or renews a holder of group and reports whether the group's unit list or nodes changed.
func (s *Service) renewLocked(key holderKey, h *holder, group string, item ownership.Item, now time.Time) bool {
	g := s.groupLocked(group)
	changed := false
	if h == nil {
		h = &holder{group: group}
		s.holders[key] = h
		g.count[key.unit]++
		changed = g.count[key.unit] == 1
	}
	node := NodeID(item.Unit.NodeID)
	changed = changed || node != h.node
	h.module, h.job = item.Unit.Module, item.Unit.Job
	h.node = node
	h.renewed = now
	h.expires = now.Add(s.lease)
	if changed {
		g.version++
	}
	return changed
}

// dropAndMark removes a holder and, when its unit left the group, records the group as changed.
func (s *Service) dropAndMark(key holderKey, h *holder, changed map[string]uint64) {
	if s.dropLocked(key, h) {
		changed[h.group] = s.groups[h.group].version
	}
}

// dropLocked removes a holder and reports whether its unit left the group.
func (s *Service) dropLocked(key holderKey, h *holder) bool {
	delete(s.holders, key)
	g := s.groups[h.group]
	g.count[key.unit]--
	if g.count[key.unit] > 0 {
		return false
	}
	delete(g.count, key.unit)
	g.version++
	return true
}

// notifiersLocked returns the notifications of the changed groups that have a running runtime; groups without one
// are dropped from changed, as nobody decides for them.
func (s *Service) notifiersLocked(changed map[string]uint64) []func() {
	var notify []func()
	for name := range changed {
		g := s.groups[name]
		if g.token == 0 {
			delete(changed, name)
			continue
		}
		if g.notify != nil {
			notify = append(notify, g.notify)
		}
	}
	return notify
}

// awaitDecisions waits, at most answerWait, until every changed group has published a decision at least as new as
// its change, or its runtime stopped.
func (s *Service) awaitDecisions(changed map[string]uint64) {
	if len(changed) == 0 {
		return
	}
	timeout := time.NewTimer(answerWait)
	defer timeout.Stop()
	for {
		s.mu.Lock()
		var wait <-chan struct{}
		for name, version := range changed {
			if g := s.groups[name]; g != nil && g.token != 0 && g.published < version {
				wait = g.decided
				break
			}
		}
		s.mu.Unlock()
		if wait == nil {
			return
		}
		select {
		case <-wait:
		case <-timeout.C:
			return
		}
	}
}
