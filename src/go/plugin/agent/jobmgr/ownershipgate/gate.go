// SPDX-License-Identifier: GPL-3.0-or-later

// Package ownershipgate connects the job manager to the collection ownership
// consumer of pkg/ownership. It owns the plugin's consumer, the registration
// of every shared job and of every process holder, and one worker that turns
// ownership changes into job checks and holder wakes. The job manager sees it
// through a per-run binding.
package ownershipgate

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// dependencyKind is the activation dependency kind the gate notifies; the
// job manager reserves it for shared jobs, named by job ID.
const dependencyKind = "ownership"

// DormantClaimGrace is how long a dormant claim keeps its unit: a claim no
// known claimant collects, such as one carried across a reload until the new
// run shows the job. The Agent replays saved configurations with no end
// marker and discovery has no completion signal, so a fixed bound decides:
// equal to ownership.DefaultLease, below ownership.NoAnswerGrace. The bound
// counts from the claim's first dormant moment, so consecutive reloads do not
// extend it.
const DormantClaimGrace = 30 * time.Second

// Consumer is the part of *ownership.Consumer the gate uses.
type Consumer interface {
	Set(key string, u ownership.Unit) ownership.Decision
	SetCollecting(key string, collecting bool)
	Remove(key string)
	Decision(key string) (ownership.Decision, bool)
	Run(ctx context.Context)
}

// Checker submits the ownership check of one job on the job's lane. The
// check stops an installed job whose member no longer collects its unit.
type Checker interface {
	CheckOwnership(ctx context.Context, id string) error
}

// Config configures a Gate.
type Config struct {
	// PluginName labels every unit's module as "<plugin>/<module>" and names
	// the consumer.
	PluginName string
	// RunDir and AuthToken locate and authenticate the provider; see
	// package netipcenv.
	RunDir    string
	AuthToken uint64
	Log       *logger.Logger
	// Now is the gate's clock for claim deadlines; nil means time.Now.
	Now func() time.Time
}

// Gate is the process-owned ownership gate of one plugin.
type Gate struct {
	plugin   string
	consumer Consumer
	log      *logger.Logger
	now      func() time.Time
	wake     chan struct{}

	mu   sync.Mutex
	jobs map[string]*registration // job ID or holder key → registration
	run  *Run                     // current run
	// checks holds job IDs queued by Recheck, checked whatever their decision.
	checks map[string]struct{}

	// notifyMu guards only the change bookkeeping, so the consumer's callback
	// never waits on registration work.
	notifyMu sync.Mutex
	notify   *subscription       // current run's dependency subscription
	dirty    map[string]struct{} // job IDs and holder keys whose decision may have changed
	holders  map[string]struct{} // registered holder keys; never job dependencies
}

type subscription struct {
	notify func(kind, name string)
}

type registration struct {
	unit      ownershipunit.Unit
	claimant  string
	deadline  time.Time // zero while held; a dormant registration ends at it
	installed bool
	warned    ownership.Status // last uncoordinated answer reported at registration
	// holder is the run whose process component holds the key, and wake its
	// change notification; nil for a job.
	holder *Run
	wake   func()
}

// New returns a gate with its own consumer. The consumer opens no session
// until a shared job registers a unit.
func New(cfg Config) (*Gate, error) {
	if cfg.PluginName == "" {
		return nil, errors.New("ownership gate: plugin name is required")
	}
	g := newGate(cfg, nil)
	consumer, err := ownership.NewConsumer(ownership.ConsumerConfig{
		RunDir:    cfg.RunDir,
		AuthToken: cfg.AuthToken,
		Name:      cfg.PluginName,
		OnChange:  g.onChange,
		Log:       g.log,
	})
	if err != nil {
		return nil, err
	}
	g.consumer = consumer
	return g, nil
}

// NewWithConsumer returns a gate around consumer; cfg's provider fields are
// not used. The consumer's OnChange MUST call the returned gate's OnChange.
func NewWithConsumer(cfg Config, consumer Consumer) (*Gate, error) {
	if cfg.PluginName == "" || consumer == nil {
		return nil, errors.New("ownership gate: plugin name and consumer are required")
	}
	return newGate(cfg, consumer), nil
}

func newGate(cfg Config, consumer Consumer) *Gate {
	log, now := cfg.Log, cfg.Now
	if log == nil {
		log = logger.New()
	}
	if now == nil {
		now = time.Now
	}
	return &Gate{
		plugin:   cfg.PluginName,
		consumer: consumer,
		log:      log,
		now:      now,
		wake:     make(chan struct{}, 1),
		jobs:     make(map[string]*registration),
		dirty:    make(map[string]struct{}),
		holders:  make(map[string]struct{}),
		checks:   make(map[string]struct{}),
	}
}

// OnChange is the consumer's change callback. It never blocks: it wakes the
// job's activation through the current run's dependency subscription and
// queues the job or holder for the worker. It runs on the consumer's loop,
// which also renews every lease, so a holder is woken by the worker instead.
func (g *Gate) OnChange(key string) { g.onChange(key) }

func (g *Gate) onChange(key string) {
	g.notifyMu.Lock()
	sub := g.notify
	if _, holder := g.holders[key]; holder {
		sub = nil
	}
	g.dirty[key] = struct{}{}
	g.notifyMu.Unlock()
	g.signal()
	if sub != nil {
		sub.notify(dependencyKind, key)
	}
}

func (g *Gate) markHolder(key string, holder bool) {
	g.notifyMu.Lock()
	if holder {
		g.holders[key] = struct{}{}
	} else {
		delete(g.holders, key)
	}
	g.notifyMu.Unlock()
}

// queueCheck queues the job's check for the worker, which submits it when
// the job's unit does not collect. It takes no gate lock.
func (g *Gate) queueCheck(id string) {
	g.notifyMu.Lock()
	g.dirty[id] = struct{}{}
	g.notifyMu.Unlock()
	g.signal()
}

func (g *Gate) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// SubscribeDependencies binds the dependency notifications of one run.
func (g *Gate) SubscribeDependencies(notify func(kind, name string)) func() {
	sub := &subscription{
		notify: notify,
	}
	g.notifyMu.Lock()
	g.notify = sub
	g.notifyMu.Unlock()
	return func() {
		g.notifyMu.Lock()
		if g.notify == sub {
			g.notify = nil
		}
		g.notifyMu.Unlock()
	}
}

// Run runs the consumer and the gate worker until ctx ends. Nothing is
// released on the way out: a quickly restarted plugin keeps its units.
func (g *Gate) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { g.consumer.Run(ctx) })
	defer wg.Wait()

	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		g.armExpiry(timer)
		select {
		case <-ctx.Done():
			return
		case <-g.wake:
			g.drain(ctx)
		case <-timer.C:
			g.expire()
		}
	}
}

// NewRun binds a new run generation and makes it current. Runtimes of the
// previous run are gone, so no registration is installed any more, and every
// registration is carried: dormant until a commit of the new run names a
// claimant for its job, with the deadline it already had or one from now.
func (g *Gate) NewRun() *Run {
	run := &Run{
		gate: g,
	}
	g.mu.Lock()
	g.run = run
	deadline := g.now().Add(DormantClaimGrace)
	for id, r := range g.jobs {
		if r.installed {
			r.installed = false
			g.consumer.SetCollecting(id, false)
		}
		if r.deadline.IsZero() {
			r.deadline = deadline
		}
	}
	g.mu.Unlock()
	g.signal()
	return run
}

// Claims returns the claims the gate holds, by job ID.
func (g *Gate) Claims() map[string]Claim {
	g.mu.Lock()
	defer g.mu.Unlock()
	claims := make(map[string]Claim, len(g.jobs))
	for id, r := range g.jobs {
		claims[id] = Claim{
			Unit:     r.unit,
			Claimant: r.claimant,
			Deadline: r.deadline,
		}
	}
	return claims
}

func (g *Gate) armExpiry(timer *time.Timer) {
	g.mu.Lock()
	var next time.Time
	for _, r := range g.jobs {
		if !r.deadline.IsZero() && (next.IsZero() || r.deadline.Before(next)) {
			next = r.deadline
		}
	}
	now := g.now()
	g.mu.Unlock()
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	if next.IsZero() {
		timer.Reset(time.Hour)
		return
	}
	timer.Reset(max(next.Sub(now), 0))
}

// expire releases every dormant registration past its deadline. The job's
// record's dormant claim reads as no claim and ends at its next commit. It
// takes no lane: a build in flight either finds no registration at its
// deciding read, or registers the unit afresh at installation and is checked
// at the unit's first answer that does not grant it.
func (g *Gate) expire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	for id, r := range g.jobs {
		if !r.deadline.IsZero() && !now.Before(r.deadline) {
			g.removeLocked(id)
		}
	}
}

// drain checks every job whose decision may have changed, and every job
// queued by Recheck. A job that does not collect is checked on its lane even
// when no runtime is installed yet: an installation prepared before the
// change may still apply. A holder of the current run is woken whatever its
// decision; a holder carried from a previous run is not. The worker writes no
// warnings: the consumer reports each unit's uncoordinated answer. Its only
// line is a debug note for a check that a stopping run rejects, written
// outside the gate mutex.
func (g *Gate) drain(ctx context.Context) {
	g.notifyMu.Lock()
	dirty := g.dirty
	g.dirty = make(map[string]struct{})
	g.notifyMu.Unlock()

	g.mu.Lock()
	run := g.run
	checks := slices.Collect(maps.Keys(g.checks))
	var wakes []func()
	for id := range dirty {
		r := g.jobs[id]
		if r == nil {
			continue
		}
		if r.holder != nil {
			if r.holder == run && r.wake != nil {
				wakes = append(wakes, r.wake)
			}
			continue
		}
		decision, ok := g.consumer.Decision(id)
		if !ok {
			continue
		}
		if _, queued := g.checks[id]; !decision.Collect && !queued {
			checks = append(checks, id)
		}
	}
	clear(g.checks)
	var checker Checker
	if run != nil {
		checker = run.checker
	}
	g.mu.Unlock()
	for _, wake := range wakes {
		wake()
	}
	if checker == nil {
		return
	}
	for _, id := range checks {
		if ctx.Err() != nil {
			return
		}
		if err := checker.CheckOwnership(ctx, id); err != nil {
			// A stopping run rejects work; its successor builds through the gate.
			g.log.Debugf("ownership gate: check of job %q not submitted: %v", id, err)
		}
	}
}

// warningLocked returns the warning about a job that registers on a unit
// that collects without coordination, once per answer. An invalid unit is
// never sent, so the warning carries the reason. The caller writes it after
// releasing the gate mutex.
func (g *Gate) warningLocked(r *registration, d ownership.Decision) string {
	switch d.Answer {
	case ownership.StatusNoGroup, ownership.StatusInvalidUnit:
		if r.warned != d.Answer {
			r.warned = d.Answer
			reason := "the unit is " + d.Answer.String()
			if err := g.wire(r.unit).Validate(); err != nil {
				reason = err.Error()
			}
			return fmt.Sprintf("collection ownership: job %q collects without coordination: %s",
				r.unit.Label.Module+"/"+r.unit.Label.Job, reason)
		}
	default:
		r.warned = d.Answer
	}
	return ""
}

func (g *Gate) wire(u ownershipunit.Unit) ownership.Unit {
	wire := ownership.Unit{
		ID:     u.ID,
		Group:  u.Group,
		Module: g.plugin + "/" + u.Label.Module,
		Job:    u.Label.Job,
	}
	if node, err := uuid.Parse(u.Node); u.Node != "" && err == nil {
		wire.NodeID = node
	}
	return wire
}

func sameUnit(a, b ownershipunit.Unit) bool { return a.ID == b.ID && a.Group == b.Group }
