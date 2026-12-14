// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/protocol"
	ipc "github.com/netdata/plugin-ipc/src/go/pkg/netipc/service/collection_ownership"
)

// callTimeout bounds each call in a renewal cycle.
const callTimeout = 5 * time.Second

// idleWait is how long Run sleeps with no unit and no pending release; Set
// wakes it earlier.
const idleWait = time.Hour

// Decision says whether a job collects its unit.
type Decision struct {
	Collect bool
	// Answer is the provider's last answer for the unit: StatusNone before
	// the first, StatusInvalidUnit for a unit the consumer does not send
	// because it breaks the contract.
	Answer Status
}

// ConsumerConfig configures a Consumer.
type ConsumerConfig struct {
	// RunDir and AuthToken locate and authenticate the endpoint; see
	// package netipcenv.
	RunDir    string
	AuthToken uint64
	// Name is the plugin name sent with every request, 1 to 64 bytes.
	Name string
	// OnChange, when set, is called from Run's goroutine, outside the
	// consumer's lock, after the decision of job key may have changed. It
	// carries no decision: a Set or Remove can race with the call. The read
	// of Decision that starts or stops the job MUST be serialized with the
	// job's Set and Remove calls (in the go.d job manager, the job's lane);
	// a read from any other goroutine is only a hint. Set returns the
	// decision a job starts with.
	OnChange func(key string)
	Log      *logger.Logger

	now func() time.Time
}

// Consumer keeps the ownership of a plugin's units: it renews every unit on
// the provider, follows the answers, and falls back to the rules in
// ARCHITECTURE.md when there is no authoritative answer.
//
// Jobs are identified by a caller key. Several jobs may hold the same unit;
// the consumer sends it once and releases it when the last job goes.
type Consumer struct {
	cfg ConsumerConfig
	id  uint64
	log *logger.Logger
	now func() time.Time

	wake chan struct{}

	mu       sync.Mutex
	jobs     map[string]*consumerJob
	units    map[unitKey]*unitState
	releases map[unitKey]*pendingRelease
	instance uint64
	lease    time.Duration
	renew    time.Duration

	// Only the goroutine running renewal cycles uses these fields.
	client  *ipc.Client
	outage  bool
	recheck time.Time // one early cycle shared by all newly pending units
}

type consumerJob struct {
	unit       Unit
	invalid    bool
	collecting bool
}

type unitState struct {
	// unit is the unit as sent: see report.
	unit Unit
	jobs map[string]*consumerJob
	// Armed until a definitive answer or uncoordinated collection starts.
	fallbackAt time.Time
	// A replacement created while a request is in flight was not in its snapshot.
	inSnapshot bool
	// answer is the last answer; collect follows the rules from it.
	answer  Status
	collect bool
}

type pendingRelease struct {
	unit  Unit
	since time.Time
}

// NewConsumer returns a consumer with a new random consumer identity. Run
// renews its units.
func NewConsumer(cfg ConsumerConfig) (*Consumer, error) {
	if len(cfg.Name) == 0 || len(cfg.Name) > protocol.OwnershipConsumerNameMax || hasNUL(cfg.Name) {
		return nil, fmt.Errorf("ownership: consumer name must be 1 to %d bytes without NUL", protocol.OwnershipConsumerNameMax)
	}
	id, err := newConsumerID()
	if err != nil {
		return nil, err
	}
	c := &Consumer{
		cfg:      cfg,
		id:       id,
		log:      cfg.Log,
		now:      cfg.now,
		wake:     make(chan struct{}, 1),
		jobs:     make(map[string]*consumerJob),
		units:    make(map[unitKey]*unitState),
		releases: make(map[unitKey]*pendingRelease),
		lease:    DefaultLease,
		renew:    DefaultRenew,
	}
	if c.log == nil {
		c.log = logger.New()
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

func newConsumerID() (uint64, error) {
	var b [8]byte
	for {
		if _, err := rand.Read(b[:]); err != nil {
			return 0, fmt.Errorf("ownership: generating a consumer id: %w", err)
		}
		if id := binary.LittleEndian.Uint64(b[:]); id != 0 {
			return id, nil
		}
	}
}

// Set adds the job key holding unit u, or moves it to u, and returns its
// decision. A unit that breaks the contract is not sent; its jobs collect
// with the answer StatusInvalidUnit, which the caller reports with the
// reason from Unit.Validate. Set writes no log: callers may hold their own
// locks around it.
func (c *Consumer) Set(key string, u Unit) Decision {
	err := u.Validate()

	c.mu.Lock()
	defer c.mu.Unlock()
	prev, existed := c.jobs[key]
	if existed && !prev.invalid && err == nil && prev.unit.key() == u.key() {
		prev.unit = u
		st := c.units[u.key()]
		st.report()
		return st.decision()
	}

	c.detachLocked(key)
	job := &consumerJob{unit: u}
	if existed && prev.unit.key() == u.key() {
		job.collecting = prev.collecting
	}
	c.jobs[key] = job

	if err != nil {
		job.invalid = true
		return Decision{Collect: true, Answer: StatusInvalidUnit}
	}

	st, ok := c.units[u.key()]
	if !ok {
		st = &unitState{
			unit: u, jobs: make(map[string]*consumerJob),
			fallbackAt: c.now().Add(NoAnswerGrace), answer: StatusNone,
		}
		c.units[u.key()] = st
		delete(c.releases, u.key())
		c.signal()
	}
	st.jobs[key] = job
	st.report()
	return st.decision()
}

// SetCollecting records whether the job collects its unit now. The provider
// learns it at the next renewal.
func (c *Consumer) SetCollecting(key string, collecting bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if job, ok := c.jobs[key]; ok {
		job.collecting = collecting
	}
}

// Remove drops the job key. When it was the last job of its unit, the unit
// is released on the provider at once.
func (c *Consumer) Remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.detachLocked(key)
	delete(c.jobs, key)
}

// detachLocked removes key from its unit and queues the unit's release when
// no job is left. Otherwise the unit reports its remaining jobs; its answer
// and collecting state stay.
func (c *Consumer) detachLocked(key string) {
	job, ok := c.jobs[key]
	if !ok || job.invalid {
		return
	}
	st := c.units[job.unit.key()]
	if st == nil {
		return
	}
	delete(st.jobs, key)
	if len(st.jobs) == 0 {
		delete(c.units, job.unit.key())
		c.releases[job.unit.key()] = &pendingRelease{unit: st.unit, since: c.now()}
		c.signal()
		return
	}
	st.report()
}

// report sets the unit as sent from its jobs, so it does not depend on the
// order the jobs were added in: the labels of the job with the smallest key,
// and the first node a job knows, in key order. A job that does not know its
// node yet never hides a node another job knows.
func (st *unitState) report() {
	keys := slices.Sorted(maps.Keys(st.jobs))
	st.unit = st.jobs[keys[0]].unit
	for _, k := range keys {
		if node := st.jobs[k].unit.NodeID; node != ([16]byte{}) {
			st.unit.NodeID = node
			return
		}
	}
}

// Decision returns the job's decision.
func (c *Consumer) Decision(key string) (Decision, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	job, ok := c.jobs[key]
	if !ok {
		return Decision{}, false
	}
	if job.invalid {
		return Decision{Collect: true, Answer: StatusInvalidUnit}, true
	}
	return c.units[job.unit.key()].decision(), true
}

// ID returns the consumer identity sent with every request.
func (c *Consumer) ID() uint64 { return c.id }

func (st *unitState) decision() Decision {
	return Decision{Collect: st.collect, Answer: st.answer}
}

func (c *Consumer) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Run renews the units until ctx ends. It does not release anything on the
// way out, so a quickly restarted plugin keeps its units.
func (c *Consumer) Run(ctx context.Context) {
	defer c.closeClient()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-c.wake:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		started := c.now()
		c.cycle(ctx)
		if c.outage {
			// Renewals are not landing: keep a full interval between attempts
			// instead of retrying a provider that times out back to back.
			started = c.now()
		}
		timer.Reset(c.nextWait(started))
	}
}

// nextWait takes the earliest of regular renewal, a pending recheck and
// the end of any unit's grace period.
func (c *Consumer) nextWait(started time.Time) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.units) == 0 && len(c.releases) == 0 {
		return idleWait
	}
	next := started.Add(c.renew)
	if !c.recheck.IsZero() && c.recheck.Before(next) {
		next = c.recheck
	}
	for _, st := range c.units {
		if !st.fallbackAt.IsZero() && st.fallbackAt.Before(next) {
			next = st.fallbackAt
		}
	}
	return max(next.Sub(c.now()), 0)
}

func (c *Consumer) closeClient() {
	if c.client != nil {
		c.client.Close()
		c.client = nil
	}
}

// cycle sends every unit and pending release once and applies the answers.
func (c *Consumer) cycle(ctx context.Context) {
	if !c.now().Before(c.recheck) {
		c.recheck = time.Time{}
	}
	items := c.snapshot()
	if len(items) == 0 {
		c.recheck = time.Time{}
		c.closeClient()
		return
	}
	err := c.send(ctx, items)
	if err != nil {
		c.recheck = time.Time{}
		if !c.outage {
			c.log.Warningf("collection ownership: provider unreachable, keeping the current decisions: %v", err)
		}
		c.outage = true
	} else if c.outage {
		c.log.Infof("collection ownership: provider reachable again")
		c.outage = false
	}
	if c.expire() {
		c.closeClient()
	}
}

func (c *Consumer) snapshot() []protocol.OwnershipRequestItem {
	c.mu.Lock()
	defer c.mu.Unlock()
	// This snapshot includes every change that signaled before we took the
	// lock, even when the timer and wake channel were ready together.
	select {
	case <-c.wake:
	default:
	}

	// Releases go first so they can free capacity for new units.
	items := make([]protocol.OwnershipRequestItem, 0, len(c.units)+len(c.releases))
	for _, rel := range c.releases {
		items = append(items, wireItem(rel.unit, protocol.OwnershipIntentRelease))
	}
	for _, st := range c.units {
		st.inSnapshot = true
		item := wireItem(st.unit, protocol.OwnershipIntentRenew)
		for _, job := range st.jobs {
			if job.collecting {
				item.Flags = protocol.OwnershipFlagCollecting
				break
			}
		}
		items = append(items, item)
	}
	return items
}

func wireItem(u Unit, intent uint16) protocol.OwnershipRequestItem {
	return protocol.OwnershipRequestItem{
		Intent: intent,
		NodeID: u.NodeID,
		Group:  []byte(u.Group),
		Unit:   []byte(u.ID),
		Module: []byte(u.Module),
		Job:    []byte(u.Job),
	}
}

// send sends items in requests that fit MaxRequestBytes and applies each
// reply. It stops at the first failed call.
func (c *Consumer) send(ctx context.Context, items []protocol.OwnershipRequestItem) error {
	if c.client == nil {
		c.client = ipc.NewClient(c.cfg.RunDir, ServiceName, clientConfig(c.cfg.AuthToken))
		c.client.SetCallTimeout(uint32(callTimeout.Milliseconds()))
	}
	stop := context.AfterFunc(ctx, c.client.Abort)
	defer stop()
	if !c.client.Ready() {
		// Refresh reports a state change, not readiness.
		c.client.Refresh()
	}
	if !c.client.Ready() {
		// Refresh does not retry a rejected handshake (another token, an
		// incompatible peer): a new client next cycle starts over.
		state := c.client.Status().State
		c.closeClient()
		return fmt.Errorf("connecting: %s", stateName(state))
	}

	for len(items) > 0 {
		req, n, err := c.nextRequest(items)
		if err != nil {
			return err
		}
		view, err := c.client.Call(req)
		if err != nil {
			return err
		}
		statuses := make([]Status, view.ItemCount)
		for i := range view.ItemCount {
			s, err := view.Status(i)
			if err != nil {
				return err
			}
			statuses[i] = Status(s)
		}
		c.apply(req.Items, statuses, view.ProviderInstance, view.LeaseMs, view.RenewMs)
		items = items[n:]
	}
	return nil
}

var errItemTooLarge = errors.New("ownership: one unit does not fit a request")

func stateName(state ipc.ClientState) string {
	switch state {
	case ipc.StateDisconnected:
		return "disconnected"
	case ipc.StateConnecting:
		return "connecting"
	case ipc.StateReady:
		return "ready"
	case ipc.StateNotFound:
		return "endpoint not found"
	case ipc.StateAuthFailed:
		return "authentication failed"
	case ipc.StateIncompatible:
		return "incompatible peer"
	case ipc.StateBroken:
		return "connection broken"
	}
	return fmt.Sprintf("state %d", state)
}

// nextRequest takes the longest prefix of items whose request fits
// MaxRequestBytes. Every item costs at most its own size plus 8 bytes of
// directory and 7 of padding, so the sum is an upper bound.
func (c *Consumer) nextRequest(items []protocol.OwnershipRequestItem) (*protocol.OwnershipRequest, int, error) {
	req := &protocol.OwnershipRequest{ConsumerID: c.id, ConsumerName: []byte(c.cfg.Name)}
	size, err := protocol.OwnershipRequestSize(req)
	if err != nil {
		return nil, 0, err
	}
	n := 0
	for n < len(items) {
		cost := protocol.OwnershipReqItemHdrSize + len(items[n].Group) + len(items[n].Unit) +
			len(items[n].Module) + len(items[n].Job) + 4 + protocol.LookupDirEntrySize + 7
		if size+cost > MaxRequestBytes {
			break
		}
		size += cost
		n++
	}
	if n == 0 {
		return nil, 0, errItemTooLarge
	}
	req.Items = items[:n]
	return req, n, nil
}

// apply records one reply. items and statuses have the same length; the
// typed client checked the count and the intent of every status.
func (c *Consumer) apply(items []protocol.OwnershipRequestItem, statuses []Status, instance uint64, leaseMs, renewMs uint32) {
	var changes []string
	var started []Unit
	var logs []func()

	c.mu.Lock()
	if c.instance != 0 && c.instance != instance {
		logs = append(logs, func() { c.log.Infof("collection ownership: provider restarted") })
	}
	c.instance = instance
	c.lease = time.Duration(leaseMs) * time.Millisecond
	c.renew = min(max(time.Duration(renewMs)*time.Millisecond, MinRenew), max(c.lease/2, MinRenew))

	now := c.now()
	for i, item := range items {
		key := unitKey{group: string(item.Group), id: string(item.Unit)}
		if item.Intent == protocol.OwnershipIntentRelease {
			delete(c.releases, key)
			continue
		}
		st := c.units[key]
		if st == nil || !st.inSnapshot {
			continue
		}
		before := st.decision()
		// Publication runs independently of the request. Recheck a transition
		// once, without polling faster throughout a long election.
		if statuses[i] == StatusPending && before.Answer != StatusPending && c.recheck.IsZero() {
			c.recheck = now.Add(MinRenew)
		}
		if msg := st.answered(statuses[i], now); msg != "" {
			job := st.unit.jobLabel()
			logs = append(logs, func() { c.log.Errorf("collection ownership: unit %q (job %q): %s", key.id, job, msg) })
		}
		// A late PENDING must grant collection before the next batch.
		if st.startIfDue(now) {
			started = append(started, st.unit)
		}
		if after := st.decision(); after != before {
			changes = st.appendChanges(changes)
		}
	}
	c.mu.Unlock()

	for _, l := range logs {
		l()
	}
	c.notify(changes, started)
}

// answered applies one answer and returns an error message when the unit
// starts to collect without coordination.
func (st *unitState) answered(status Status, now time.Time) string {
	prev := st.answer
	st.answer = status
	if status == StatusPending {
		// Only a timely reply can extend an active grace period.
		if !st.fallbackAt.IsZero() && !now.After(st.fallbackAt) {
			st.fallbackAt = now.Add(NoAnswerGrace)
		}
		return ""
	}
	st.fallbackAt = time.Time{}
	switch status {
	case StatusOwned:
		st.collect = true
	case StatusStandby:
		st.collect = false
	case StatusNoGroup, StatusInvalidUnit:
		st.collect = true
		if prev != status {
			return "the provider answered " + status.String() + "; collecting without coordination"
		}
	}
	return ""
}

func (st *unitState) appendChanges(changes []string) []string {
	return append(changes, slices.Sorted(maps.Keys(st.jobs))...)
}

func (st *unitState) startIfDue(now time.Time) bool {
	if st.fallbackAt.IsZero() || now.Before(st.fallbackAt) {
		return false
	}
	st.fallbackAt = time.Time{}
	st.collect = true
	return true
}

// expire covers units that received no reply and drops unsent releases
// once their leases have ended. It reports whether nothing is left to send.
func (c *Consumer) expire() (idle bool) {
	var changes []string
	var started []Unit

	c.mu.Lock()
	now := c.now()
	for _, st := range c.units {
		if st.startIfDue(now) {
			started = append(started, st.unit)
			changes = st.appendChanges(changes)
		}
	}
	for key, rel := range c.releases {
		if now.Sub(rel.since) >= c.lease {
			delete(c.releases, key)
		}
	}
	idle = len(c.units) == 0 && len(c.releases) == 0
	c.mu.Unlock()

	c.notify(changes, started)
	return idle
}

func (c *Consumer) notify(keys []string, started []Unit) {
	for _, u := range started {
		c.log.Warningf("collection ownership: unit %q (job %q) had no answer for %s; collecting",
			u.ID, u.jobLabel(), NoAnswerGrace)
	}
	if c.cfg.OnChange == nil {
		return
	}
	for _, key := range keys {
		c.cfg.OnChange(key)
	}
}
