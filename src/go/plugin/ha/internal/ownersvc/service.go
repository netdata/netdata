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

// Service serves collection ownership for the groups of one process. It is safe for concurrent use.
type Service struct {
	endpoint   Endpoint
	log        *logger.Logger
	now        func() time.Time
	instance   uint64
	leaseTerm  time.Duration
	renewEvery time.Duration
	start      time.Time
	// newServer creates the endpoint's server; tests replace it.
	newServer func(Endpoint, ownership.Provider, *logger.Logger) server

	mu        sync.Mutex
	leases    map[leaseKey]*lease
	groups    map[string]*groupEntry
	nextToken uint64
	wanted    chan struct{} // closed by the first registration: the endpoint is served from then on
	listening chan struct{} // closed once the endpoint first accepts connections; only tests wait on it
}

type server interface {
	Run() error
	Stop()
	Listening() <-chan struct{}
}

// leaseKey names one lease: a consumer, the group as the consumer spells it, and the unit.
type leaseKey struct {
	consumer uint64
	spelling string
	unit     string
}

// lease is one consumer's lease on a unit under one spelling of its group.
type lease struct {
	// group is the group the spelling resolved to at the latest renewal.
	group   string
	module  string
	job     string
	node    peer.NodeID
	renewed time.Time
	expires time.Time
}

// groupEntry is what the service knows of one group: its running runtime, if any, and the answers it published.
type groupEntry struct {
	token  uint64 // of the running runtime's registration; 0 when none runs
	notify func()
	// stopped is when the last runtime stopped; zero while one runs or before any ran.
	stopped time.Time
	// leasesPerUnit is the number of live leases per unit; its keys are the group's units on this member.
	leasesPerUnit map[string]int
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
		endpoint:   endpoint,
		log:        log,
		now:        time.Now,
		instance:   binary.LittleEndian.Uint64(b[:]) | 1,
		leaseTerm:  ownership.DefaultLease,
		renewEvery: ownership.DefaultRenew,
		start:      time.Now(),
		newServer:  newOwnershipServer,
		leases:     make(map[leaseKey]*lease),
		groups:     make(map[string]*groupEntry),
		wanted:     make(chan struct{}),
		listening:  make(chan struct{}),
	}
}

func newOwnershipServer(e Endpoint, p ownership.Provider, log *logger.Logger) server {
	return ownership.NewServer(e.RunDir, e.AuthToken, p, log)
}

// Listening is closed once the endpoint first accepts connections. Only tests wait on it.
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
	// Only tests wait for the first listening server; a server that is opened again does not close it twice.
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
	sweep := time.NewTicker(s.leaseTerm)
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

// sweep drops expired leases of groups whose runtime does not run, so leases of departed groups and consumers do
// not accumulate, and forgets groups left with nothing. A running group's runtime expires its own leases when it
// reads its units.
func (s *Service) sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for key, l := range s.leases {
		if s.groups[l.group].token == 0 && !now.Before(l.expires) {
			s.dropLocked(key, l)
		}
	}
	for name, g := range s.groups {
		if g.token == 0 && len(g.leasesPerUnit) == 0 && !s.recentlyStopped(g, now) {
			delete(s.groups, name)
		}
	}
}

func (s *Service) groupLocked(name string) *groupEntry {
	g := s.groups[name]
	if g == nil {
		g = &groupEntry{
			leasesPerUnit: make(map[string]int),
			answers:       make(map[string]ownership.Status),
			decided:       make(chan struct{}),
		}
		s.groups[name] = g
	}
	return g
}

func (s *Service) recentlyStopped(g *groupEntry, now time.Time) bool {
	return !g.stopped.IsZero() && now.Sub(g.stopped) < undecidedGrace
}
