// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"

	"gopkg.in/yaml.v2"
)

// DiscoveredJobCandidate identifies one observed membership lifetime, not merely
// a configuration hash. Removing and re-adding an equal config changes Incarnation.
type DiscoveredJobCandidate struct {
	Config      confgroup.Config
	Source      string
	Incarnation uint64
}

// DiscoveredJobInventory is a complete observation for one exact job in an output lane.
// Sources preserves source-slot presence through rejected or malformed replacement.
// A source lifetime changes only after the slot disappears for this identity.
type DiscoveredJobInventory struct {
	FullName   string
	Module     string
	Name       string
	Version    uint64
	Candidates []DiscoveredJobCandidate
	Sources    map[string]uint64
	AutoEnable bool
}

// DiscoveredJobInventoryBatch preserves ordered source lifetime facts while releasing
// executable work only after the complete observation batch has been applied.
type DiscoveredJobInventoryBatch struct {
	FullName     string
	Observations []DiscoveredJobInventory
}

type sourceObservation struct {
	Key      candidateKey
	Priority int
	Lifetime uint64
}

// History can remain authoritative after its executable membership is pruned.
type sourceSelection struct {
	Observation sourceObservation
	Member      *candidateEntry
}

func observeCandidate(entry *candidateEntry) *sourceObservation {
	return &sourceObservation{Key: entry.Key, Priority: entry.Candidate.Config.SourceTypePriority(), Lifetime: entry.SourceLifetime}
}

type candidateKey struct {
	Source      string
	Incarnation uint64
	UID         string
	Pipeline    string
}

type candidateWorkToken struct {
	Run       uint64
	Intent    uint64
	Attempt   uint64
	Candidate candidateKey
}

type candidateWakeToken struct {
	Run      uint64
	Intent   uint64
	Schedule uint64
}

type candidateWork struct {
	Token       candidateWorkToken
	Config      confgroup.Config
	Tentative   bool
	Predecessor uint64
}

type candidateWake struct {
	Token candidateWakeToken
	Due   int64
	// Source marks a deferred-selection estimate, not ordinary recovery authority.
	Source bool
}

type candidateBinding struct {
	Config confgroup.Config
	Key    candidateKey
	Health dyncfg.Status
	Listed bool
	Stamp  uint64
}

type candidateEnablement uint8

const (
	candidatePassive candidateEnablement = iota
	candidateEnabled
	candidateDisabled
)

type candidatePhase uint8

const (
	candidateDormant candidatePhase = iota
	candidatePreparing
	candidateWaitingPhase
	candidateStarting
	candidateRunning
	candidateRetryWait
	candidateFailedManual
	candidateBlocked
)

type candidateScope uint8

const (
	candidateSourceAlternatives candidateScope = iota
	candidateExactConfig
)

type candidateOutcomeKind uint8

const (
	candidateAdmitted candidateOutcomeKind = iota
	candidateRejected
	candidateFailed
	candidateWaiting
	candidateFrameworkBlocked
	candidateSourceRevoked
	candidateAdmittedInvalid
)

type candidateBlockPolicy uint8

const (
	candidateBlockQuarantined candidateBlockPolicy = iota
	candidateBlockAcceptedWait
	candidateBlockFailedRetry
)

type candidateManualReason uint8

const (
	candidateManualNone candidateManualReason = iota
	candidateManualSourceRevoked
	candidateManualPreparationInvalid
)

type candidateOutcome struct {
	Kind  candidateOutcomeKind
	Block candidateBlockPolicy
	// AdmitWaiting preserves the source-specific dependency/vnode acceptance boundary.
	AdmitWaiting bool
	// OwnershipWait marks a wait for collection ownership: the job is
	// published as standby while it waits.
	OwnershipWait bool
	// Retry is supplied only for an eligible automatic retry.
	Retry      candidateRetryPolicy
	AfterReady bool
	// Listed supplies source-specific failed-stock removal policy.
	Listed bool
	// Ownership is what the outcome's build resolved about sharing.
	Ownership ownershipResolution
}

type candidateEntry struct {
	Candidate         DiscoveredJobCandidate
	Key               candidateKey
	SourceLifetime    uint64
	IntroducedVersion uint64
	AbsentVersion     uint64
	Observed          bool
	SourceOwned       bool
	Admitted          bool
	GrantIntent       uint64
	Rejected          bool
	TrustRevoked      bool
	Initial           bool
	Due               int64
	HasDue            bool
	NotBefore         time.Time
}

// A source admission revokes memberships replaced by a candidate introduced at
// this observation, while preserving alternatives that already survived together.
type candidateSourceAdmission struct {
	Lifetime          uint64
	IntroducedVersion uint64
}

// candidateRecord is the sole policy state for one public job identity. Its
// canonical lane serializes policy changes. Population preparation runs off-loop;
// live runtime settlement prepares only bounded entry/header changes on the loop.
type candidateRecord struct {
	Identity         jobIdentity
	competitors      map[jobIdentity]competingJob
	retiredRevisions map[jobIdentity]uint64
	Restore          candidateRestore
	Revision         uint64
	Inventory        DiscoveredJobInventory
	Cursor           *sourceObservation
	// Withdrawal provenance classifies a later invalid literal replacement. It
	// conveys no permission and never retains the withdrawn binding's payload.
	TrustWithdrawal  *sourceObservation
	InventoryReceipt [sha256.Size]byte
	Binding          *candidateBinding
	Intent           uint64
	Enablement       candidateEnablement
	Scope            candidateScope
	Phase            candidatePhase
	// OwnershipWait tells, in the waiting phase, that the wait is for
	// collection ownership. A preflight that suspends the activation keeps it,
	// and so does a dependency change that retains a new one.
	OwnershipWait bool
	// WaitToken is, in the waiting phase, the work the wait parked. A resume
	// gives that work a new attempt and a dependency change a new Active, so an
	// Active with another token has its build in flight (buildInFlight).
	WaitToken        candidateWorkToken
	SearchClosed     bool
	Entries          map[candidateKey]*candidateEntry
	Pass             []candidateKey
	PassCursor       int
	Active           *candidateWork
	Proposal         *candidateWork
	Wake             *candidateWake
	FrameworkBlocked bool
	DeferredSource   *candidateDeferredSource
	Manual           candidateManualReason
	Block            candidateBlockPolicy
	// Only the owning lane reads the ledger while preparing. Entry values stay
	// immutable until Apply merges these private changes under the controller lock.
	entryChanges     map[candidateKey]*candidateEntry
	entriesOwned     bool
	owningTier       int
	tierDirty        bool
	grantCut         uint64
	grantSelected    candidateKey
	sourceAdmissions map[string]candidateSourceAdmission
	sourceChanges    map[string]candidateSourceAdmission
	sourcesOwned     bool
	// claim is the record's claim on its ownership unit, written only by
	// prepareOwnershipClaim. The gate registration follows it.
	claim *OwnershipClaim
	// nodeRefused marks a record whose committed claim is a node refusal,
	// written only by prepareOwnershipClaim. The node index holds the job as
	// waiting exactly while it is set.
	nodeRefused bool
}

type candidateDecision struct {
	RequestRestore bool
	Ignored        bool
	Binding        *candidateBinding
	Remove         bool
	Work           *candidateWork
	Wake           *candidateWake
	Revoke         bool
}

type candidateController struct {
	mu       sync.Mutex
	run      uint64
	sequence uint64
	records  map[string]*candidateRecord
	closed   bool
	wallNow  func() time.Time
}

type candidateDelta struct {
	owner    *candidateController
	name     string
	before   *candidateRecord
	after    *candidateRecord
	Decision candidateDecision
	// resolution is what the outcome's build resolved about sharing.
	resolution ownershipResolution
	// outcome marks the delta that commits the outcome of the record's
	// activation; any other delta leaves the activation where it is.
	outcome bool
}

// Finalize the effect from the prepared state, so revocation cannot leave an old
// wake in the execution projection. This runs before callers prepare graph work.
func finalizeCandidateDelta(result **candidateDelta) {
	if delta := *result; delta != nil {
		delta.Decision.Wake = delta.after.Wake
	}
}

func newCandidateController(run uint64) *candidateController {
	return &candidateController{run: run, records: make(map[string]*candidateRecord), wallNow: time.Now}
}

func (c *candidateController) next() (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, jobmgr.ErrProcessAttemptRetired
	}
	if c.run == 0 {
		return 0, errors.New("job output: candidate controller retired")
	}
	if c.sequence == ^uint64(0) {
		return 0, errors.New("job output: candidate generation wrapped")
	}
	c.sequence++
	return c.sequence, nil
}

func (c *candidateController) prepare(name string) (*candidateDelta, error) {
	if c == nil || name == "" {
		return nil, errors.New("job output: invalid candidate identity")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, jobmgr.ErrProcessAttemptRetired
	}
	before := c.records[name]
	after := prepareCandidateRecord(before)
	return &candidateDelta{owner: c, name: name, before: before, after: after, Decision: candidateDecision{Wake: after.Wake}}, nil
}

// apply merges prepared entry changes and swaps the header after its predecessor check.
// Decision effects must be released
// after this and the corresponding graph update commit under the same claim.
func (d *candidateDelta) apply() bool {
	if d == nil || d.owner == nil {
		return false
	}
	c := d.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.records[d.name] != d.before {
		return false
	}
	if d.Decision.Ignored {
		return true
	}
	if !d.after.entriesOwned {
		for key, entry := range d.after.entryChanges {
			if entry == nil {
				delete(d.after.Entries, key)
			} else {
				d.after.Entries[key] = entry
			}
		}
	}
	if !d.after.sourcesOwned {
		for source, admission := range d.after.sourceChanges {
			d.after.sourceAdmissions[source] = admission
		}
	}
	d.after.sourceChanges = nil
	d.after.sourcesOwned = false
	d.after.entryChanges = nil
	d.after.entriesOwned = false
	d.after.Revision++
	c.records[d.name] = d.after
	// Applying twice is an error even if the lane is reserved.
	d.before = nil
	return true
}

func (c *candidateController) snapshot(name string) *candidateRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r := c.records[name]; r != nil {
		return cloneCandidateRecord(r)
	}
	return nil
}

// candidateView is the immutable, constant-size projection used outside a job's
// lane. Config maps are shared immutable input; ledger maps are never exposed.
type candidateView struct {
	Identity         jobIdentity
	Restore          candidateRestore
	Binding          *candidateBinding
	Active           *candidateWork
	Proposal         *candidateWork
	Enablement       candidateEnablement
	Phase            candidatePhase
	Intent           uint64
	SearchClosed     bool
	FrameworkBlocked bool
	Manual           candidateManualReason
}

func (c *candidateController) view(name string) *candidateView {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[name]
	if r == nil || c.closed {
		return nil
	}
	v := &candidateView{
		Identity:         r.Identity,
		Restore:          r.Restore,
		Enablement:       r.Enablement,
		Phase:            r.Phase,
		Intent:           r.Intent,
		SearchClosed:     r.SearchClosed,
		FrameworkBlocked: r.FrameworkBlocked,
		Manual:           r.Manual,
	}
	if r.Binding != nil {
		binding := *r.Binding
		v.Binding = &binding
	}
	if r.Active != nil && c.validRecord(r, r.Active.Token) {
		v.Active = cloneCandidateWork(r.Active)
	}
	if r.Proposal != nil && c.validRecord(r, r.Proposal.Token) {
		v.Proposal = cloneCandidateWork(r.Proposal)
	}
	return v
}

// ownershipWait reports whether the job's committed record waits for
// collection ownership. Status publication calls it for every accepted
// frame, so it copies nothing.
func (c *candidateController) ownershipWait(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[name]
	return r != nil && !c.closed && r.Phase == candidateWaitingPhase && r.OwnershipWait
}

func (c *candidateController) valid(name string, token candidateWorkToken) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[name]
	return !c.closed && r != nil && c.validRecord(r, token)
}

func (c *candidateController) validRecord(r *candidateRecord, token candidateWorkToken) bool {
	if token.Run != c.run {
		return false
	}
	entry := r.entry(token.Candidate)
	if entry == nil || entry.Rejected {
		return false
	}
	if r.Proposal != nil && r.Proposal.Token == token {
		return r.Proposal.Predecessor == r.Intent && candidateAuthorized(r, token.Candidate)
	}
	return r.Enablement == candidateEnabled && r.Active != nil && r.Active.Token == token && token.Intent == r.Intent && candidateAuthorized(r, token.Candidate)
}

func (c *candidateController) retire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.records = make(map[string]*candidateRecord)
}

func (c *candidateController) prepareInventory(input DiscoveredJobInventory, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	return c.prepareInventoryValidated(input, nil, now)
}

// prepareInventoryValidated quarantines metadata-invalid exact memberships before
// source arbitration, while retaining their source-slot presence.
func (c *candidateController) prepareInventoryValidated(input DiscoveredJobInventory, invalid map[candidateKey]bool, now int64) (*candidateDelta, error) {
	return c.prepareInventoryBatchValidated(DiscoveredJobInventoryBatch{FullName: input.FullName, Observations: []DiscoveredJobInventory{input}}, invalid, now)
}

func (c *candidateController) prepareInventoryBatchValidated(input DiscoveredJobInventoryBatch, invalid map[candidateKey]bool, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	if input.FullName == "" || len(input.Observations) == 0 {
		return nil, errors.New("job output: invalid candidate inventory batch")
	}
	batch := DiscoveredJobInventoryBatch{FullName: input.FullName, Observations: make([]DiscoveredJobInventory, len(input.Observations))}
	for i, observation := range input.Observations {
		inv, err := normalizeCandidateInventory(observation)
		if err != nil {
			return nil, err
		}
		if inv.FullName != input.FullName || i > 0 && inv.Version <= batch.Observations[i-1].Version {
			return nil, errors.New("job output: invalid candidate inventory batch order")
		}
		batch.Observations[i] = inv
	}
	// YAML orders map keys; normalized candidates have a canonical key order.
	// Keep only the digest so replay fencing does not retain historical configs.
	encoded, err := yaml.Marshal(batch)
	if err != nil {
		return nil, fmt.Errorf("job output: encode candidate inventory receipt: %w", err)
	}
	receipt := sha256.Sum256(encoded)
	d, err := c.prepare(input.FullName)
	if err != nil {
		return nil, err
	}
	r := d.after
	last := batch.Observations[len(batch.Observations)-1]
	if last.Version < r.Inventory.Version {
		d.Decision.Ignored = true
		return d, nil
	}
	if last.Version == r.Inventory.Version {
		if receipt != r.InventoryReceipt {
			return nil, errors.New("job output: conflicting candidate inventory version")
		}
		d.Decision.Ignored = true
		return d, nil
	}
	if batch.Observations[0].Version <= r.Inventory.Version {
		return nil, errors.New("job output: overlapping candidate inventory batch")
	}
	changed := c.foldJobs(d, batch, invalid)
	d.after.InventoryReceipt = receipt
	if !changed {
		return d, nil
	}
	return d, c.reconcileSource(d, now)
}

// Fold membership and revocation facts privately. Intermediate observations never
// choose a source, admit a binding, or release executable work.
func (c *candidateController) foldInventory(d *candidateDelta, inv DiscoveredJobInventory, invalid map[candidateKey]bool) {
	r := d.after
	withdrawals := candidateTrustWithdrawals(r.Inventory, inv)
	r.Inventory = inv
	if previous := r.TrustWithdrawal; previous != nil && inv.Sources[previous.Key.Source] != previous.Lifetime {
		r.TrustWithdrawal = nil
	}
	r.prepareSourceAdmissions()
	r.ownEntries()
	for _, e := range r.entries() {
		if e.SourceOwned || e.Candidate.Config.SourceType() != confgroup.TypeDyncfg {
			e.Observed = false
		}
	}
	for _, observed := range inv.Candidates {
		key := candidateIdentity(observed)
		e := r.entry(key)
		if e == nil {
			e = &candidateEntry{Candidate: observed, Key: key, Initial: true, IntroducedVersion: inv.Version}
			r.setEntry(key, e)
		}
		e.Observed = true
		e.SourceOwned = true
		e.SourceLifetime = inv.Sources[observed.Source]
		if invalid[key] {
			e.Rejected = true
		}
	}
	withdrewBinding := r.withdrawTrust(withdrawals)
	// Stamp absence only after the complete inventory has restored all current
	// members. A surviving sibling keeps its original introduction provenance.
	for _, entry := range r.entries() {
		if entry.SourceOwned && !entry.Observed && entry.AbsentVersion == 0 {
			entry.AbsentVersion = inv.Version
		}
	}
	r.pruneRecoveryGrants()
	// Missing membership is not source removal: an admitted source grant survives
	// until a replacement is admitted, including while replacement validation runs.
	c.reconcileWork(d)
	if r.Binding != nil && (r.entry(r.Binding.Key) == nil || r.entry(r.Binding.Key).SourceOwned) && !candidateAuthorized(r, r.Binding.Key) {
		r.Binding = nil
		d.Decision.Remove = true
		if r.Proposal == nil && r.Active == nil {
			d.Decision.Revoke = true
		}
	}
	if withdrewBinding {
		r.SearchClosed = false
		r.Manual = candidateManualSourceRevoked
		r.Phase = candidateFailedManual
	}
}

// Membership authority belongs to every role naming it. Reconcile both slots
// before occupancy can suppress recovery; different-member roles remain valid.
func (c *candidateController) reconcileWork(d *candidateDelta) bool {
	r := d.after
	owner := r.executionOwner()
	proposalRevoked := r.Proposal != nil && !c.validRecord(r, r.Proposal.Token)
	if proposalRevoked {
		r.Proposal = nil
	}
	activeRevoked := r.Active != nil && !c.validRecord(r, r.Active.Token)
	if activeRevoked {
		r.Active = nil
		r.Wake = nil
		r.FrameworkBlocked = false
		r.Block = candidateBlockQuarantined
		r.Phase = candidateDormant
	}
	// Proposal owns physical execution ahead of a retained predecessor Active.
	// Losing Active must not cancel an unrelated surviving Proposal.
	if owner != nil && !c.validRecord(r, owner.Token) {
		d.Decision.Revoke = true
	}
	return proposalRevoked || activeRevoked
}

// buildInFlight reports whether the Active work has a build running or due:
// it prepares or starts, or it waits with work the wait did not park.
func (r *candidateRecord) buildInFlight() bool {
	if r.Active == nil {
		return false
	}
	switch r.Phase {
	case candidatePreparing, candidateStarting:
		return true
	case candidateWaitingPhase:
		return r.Active.Token != r.WaitToken
	default:
		return false
	}
}

func (r *candidateRecord) executionOwner() *candidateWork {
	if r.Proposal != nil {
		return r.Proposal
	}
	return r.Active
}

func normalizeCandidateInventory(input DiscoveredJobInventory) (DiscoveredJobInventory, error) {
	if input.FullName == "" || input.Version == 0 {
		return DiscoveredJobInventory{}, errors.New("job output: invalid candidate inventory")
	}
	out := input
	out.Sources = maps.Clone(input.Sources)
	if out.Sources == nil {
		out.Sources = make(map[string]uint64)
	}
	out.Candidates = make([]DiscoveredJobCandidate, 0, len(input.Candidates))
	seen := make(map[candidateKey]struct{}, len(input.Candidates))
	for _, candidate := range input.Candidates {
		if candidate.Config == nil || candidate.Config.FullName() != input.FullName || candidate.Source == "" || candidate.Incarnation == 0 {
			return DiscoveredJobInventory{}, errors.New("job output: invalid candidate membership")
		}
		config, err := candidate.Config.Clone()
		if err != nil {
			return DiscoveredJobInventory{}, fmt.Errorf("job output: clone candidate: %w", err)
		}
		if out.Module == "" && out.Name == "" {
			out.Module, out.Name = config.Module(), config.Name()
		}
		if configIdentity(config) != out.identity() {
			return DiscoveredJobInventory{}, errors.New("job output: candidate belongs to a different job")
		}
		candidate.Config = config
		key := candidateIdentity(candidate)
		if _, ok := seen[key]; ok {
			return DiscoveredJobInventory{}, errors.New("job output: duplicate candidate membership")
		}
		seen[key] = struct{}{}
		out.Candidates = append(out.Candidates, candidate)
		if _, ok := out.Sources[candidate.Source]; !ok {
			out.Sources[candidate.Source] = 1
		}
	}
	if out.Module == "" || out.Name == "" || (confgroup.Config{"module": out.Module, "name": out.Name}).FullName() != out.FullName {
		return DiscoveredJobInventory{}, errors.New("job output: inventory does not identify a job in this lane")
	}
	slices.SortFunc(out.Candidates, func(a, b DiscoveredJobCandidate) int {
		return compareCandidateKeys(candidateIdentity(a), candidateIdentity(b))
	})
	return out, nil
}

func candidateIdentity(candidate DiscoveredJobCandidate) candidateKey {
	return candidateKey{Source: candidate.Source, Incarnation: candidate.Incarnation, UID: candidate.Config.UID(), Pipeline: candidate.Config.DiscoveryPipelineID()}
}

func compareCandidateKeys(a, b candidateKey) int {
	if a.UID < b.UID {
		return -1
	}
	if a.UID > b.UID {
		return 1
	}
	if a.Source < b.Source {
		return -1
	}
	if a.Source > b.Source {
		return 1
	}
	if a.Incarnation < b.Incarnation {
		return -1
	}
	if a.Incarnation > b.Incarnation {
		return 1
	}
	if a.Pipeline < b.Pipeline {
		return -1
	}
	if a.Pipeline > b.Pipeline {
		return 1
	}
	return 0
}

func candidateAuthorized(r *candidateRecord, key candidateKey) bool {
	e := r.entry(key)
	if e == nil || e.TrustRevoked {
		return false
	}
	if e.Observed {
		return true
	}
	lifetime, present := r.Inventory.Sources[key.Source]
	return candidateRetainedGrant(r, key, e) && present && lifetime == e.SourceLifetime
}

// Readiness revokes old sibling recovery in O(1). Membership is independent of
// this retained-admission grant; a genuine pending successor keeps its exact grant.
func candidateRetainedGrant(r *candidateRecord, key candidateKey, e *candidateEntry) bool {
	if !e.Admitted {
		return false
	}
	// Source/readiness cuts retire historical recovery, not the current public
	// admission. candidateAuthorized still enforces source lifetime and trust.
	if r.Binding != nil && r.Binding.Key == key {
		return true
	}
	if e.SourceOwned && !e.Observed && e.AbsentVersion != 0 && r.sourceAdmission(e.Key.Source, e.SourceLifetime) >= e.AbsentVersion {
		return false
	}
	if r.grantCut == 0 || e.GrantIntent > r.grantCut || key == r.grantSelected {
		return true
	}
	return r.Proposal != nil && r.Proposal.Predecessor == r.Intent && r.Proposal.Token.Candidate == key
}

// Called only in population preparation, never from runtime settlement Apply.
func (r *candidateRecord) pruneRecoveryGrants() {
	r.ownEntries()
	for key, entry := range r.entries() {
		if entry.Admitted && !candidateRetainedGrant(r, key, entry) {
			entry.Admitted = false
			entry.GrantIntent = 0
		}
		if !entry.Observed && !candidateAuthorized(r, key) {
			r.removeEntry(key)
		}
	}
}

func candidateSourceBlocked(r *candidateRecord, key candidateKey) bool {
	found := false
	for _, e := range r.entries() {
		if !e.Observed || e.Key.Source != key.Source {
			continue
		}
		found = true
		if !e.Rejected && candidateAuthorized(r, e.Key) {
			return false
		}
	}
	return found
}

func candidateSourceChoice(r *candidateRecord) *sourceSelection {
	var selected *candidateEntry
	for _, e := range r.entries() {
		if !e.Observed || !e.SourceOwned || e.Rejected || !candidateAuthorized(r, e.Key) {
			continue
		}
		if selected == nil || e.Candidate.Config.SourceTypePriority() > selected.Candidate.Config.SourceTypePriority() || e.Candidate.Config.SourceTypePriority() == selected.Candidate.Config.SourceTypePriority() && compareCandidateKeys(e.Key, selected.Key) < 0 {
			selected = e
		}
	}
	// An older executor's acceptance/rejection can update consumed history.
	// The newer unconsumed source observation remains the selection cursor.
	cursor := r.Cursor
	if r.validDeferredSourceEntry() != nil {
		cursor = &r.DeferredSource.Observation
	}
	if cursor != nil {
		previous := r.entry(cursor.Key)
		lifetime, present := r.Inventory.Sources[cursor.Key.Source]
		observed := previous != nil && previous.Observed && !previous.Rejected && candidateAuthorized(r, previous.Key)
		protected := present && lifetime == cursor.Lifetime && (previous == nil || !previous.Rejected) && candidateSourceBlocked(r, cursor.Key)
		if (observed || protected) && (selected == nil || selected.Candidate.Config.SourceTypePriority() <= cursor.Priority) {
			if previous != nil && (previous.Rejected || !candidateAuthorized(r, previous.Key)) {
				previous = nil
			}
			observation := *cursor
			if observed {
				observation = *observeCandidate(previous)
			}
			return &sourceSelection{Observation: observation, Member: previous}
		}
	}
	if selected == nil {
		return nil
	}
	return &sourceSelection{Observation: *observeCandidate(selected), Member: selected}
}

func (c *candidateController) reconcileSource(d *candidateDelta, now int64) error {
	c.reconcileWork(d)
	if err := c.arbitrateSource(d); err != nil {
		return err
	}
	if err := c.progress(d, now); err != nil {
		return err
	}
	return c.reconcileProposalWake(d, now)
}

// Source selection cannot bypass recovery of the surviving continuation.
func (c *candidateController) arbitrateSource(d *candidateDelta) error {
	r := d.after
	choice := candidateSourceChoice(r)
	var observation *sourceObservation
	if choice != nil {
		observation = &choice.Observation
	}
	pending := r.deferredSourceEntry() != nil && equalSourceObservation(&r.DeferredSource.Observation, observation)
	changed := !equalSourceObservation(r.Cursor, observation)
	r.Cursor = observation
	if r.Phase == candidateBlocked && pending {
		return nil
	}
	if pending {
		r.DeferredSource = nil
	} else {
		r.cancelDeferredSource()
	}
	if r.Phase == candidateBlocked || r.awaitingSavedChild() {
		return nil
	}
	if r.Binding != nil && r.Binding.Config.SourceType() == confgroup.TypeDyncfg && !r.entry(r.Binding.Key).SourceOwned {
		return nil
	}
	// A selected admitted source remains authoritative against rejected revisions.
	if r.Binding != nil && candidateSourceBlocked(r, r.Binding.Key) {
		current := r.Binding.Config.SourceTypePriority()
		if choice == nil || choice.Observation.Priority <= current {
			return nil
		}
	}
	if choice == nil {
		if r.Binding != nil {
			r.Binding = nil
			d.Decision.Remove = true
			c.revoke(r)
			d.Decision.Revoke = true
		}
		return nil
	}
	e := choice.Member
	if e == nil {
		return nil
	}
	if r.Binding != nil && r.Binding.Key == choice.Observation.Key {
		return nil
	}
	if !changed && r.Binding == nil && !pending {
		return nil
	}
	if r.Proposal != nil && c.validRecord(r, r.Proposal.Token) && r.Proposal.Token.Candidate == choice.Observation.Key ||
		r.Active != nil && c.validRecord(r, r.Active.Token) && r.Active.Token.Candidate == choice.Observation.Key {
		return nil
	}
	// Same-tier additions belong to an existing open search. A still-observed
	// admitted incumbent is sticky even if an alternative's UID sorts first.
	if r.Binding != nil && candidateAuthorized(r, r.Binding.Key) && r.entry(r.Binding.Key).Observed && r.Binding.Config.SourceTypePriority() >= e.Candidate.Config.SourceTypePriority() {
		return nil
	}
	if r.Restore.blocked() {
		// A saved child may arrive before the file. Keep the inactive
		// reference inspectable without granting the file any work.
		return c.admit(d, e.Key, dyncfg.StatusFailed, true)
	}
	if !r.Inventory.AutoEnable {
		c.revoke(r)
		intent, err := c.next()
		if err != nil {
			return err
		}
		r.Intent = intent
		r.Enablement = candidatePassive
		r.Scope = candidateSourceAlternatives
		if e.Candidate.Config.SourceType() == confgroup.TypeDyncfg {
			r.Scope = candidateExactConfig
		}
		r.SearchClosed = false
		r.Phase = candidateDormant
		return c.admit(d, e.Key, dyncfg.StatusAccepted, true)
	}
	if r.Intent == 0 {
		intent, err := c.next()
		if err != nil {
			return err
		}
		r.Intent = intent
	}
	if !e.providerReady(c.wallNow()) {
		if e.Observed && e.SourceOwned {
			r.DeferredSource = &candidateDeferredSource{Observation: *observation}
		}
		return nil
	}
	r.cancelDeferredSource()
	r.editEntry(e.Key).consumeMinimum()
	generation, err := c.next()
	if err != nil {
		return err
	}
	attempt, err := c.next()
	if err != nil {
		return err
	}
	work := &candidateWork{Token: candidateWorkToken{Run: c.run, Intent: generation, Attempt: attempt, Candidate: e.Key}, Config: e.Candidate.Config, Tentative: true, Predecessor: r.Intent}

	r.Proposal = work
	// Initial auto-source work is enabled; existing disabled intent stays disabled
	// until this meaningful replacement is admitted.
	if r.Binding == nil {
		r.Enablement = candidateEnabled
	}
	d.Decision.Work = work
	return nil
}

func equalSourceObservation(a, b *sourceObservation) bool {
	return a == nil && b == nil || a != nil && b != nil && *a == *b
}

func (c *candidateController) revoke(r *candidateRecord) {
	r.Active = nil
	r.Proposal = nil
	r.DeferredSource = nil
	r.Wake = nil
	r.Pass = nil
	r.PassCursor = 0
	r.FrameworkBlocked = false
	r.Manual = candidateManualNone
	r.Block = candidateBlockQuarantined
}

func (c *candidateController) admit(d *candidateDelta, key candidateKey, health dyncfg.Status, listed bool) error {
	r := d.after
	e, err := r.grantRecovery(key)
	if err != nil {
		return err
	}
	r.TrustWithdrawal = nil
	if r.Manual == candidateManualSourceRevoked {
		r.Manual = candidateManualNone
	}
	stamp, err := c.next()
	if err != nil {
		return err
	}
	r.Binding = &candidateBinding{Config: e.Candidate.Config, Key: key, Health: health, Listed: listed, Stamp: stamp}
	if pending := r.DeferredSource; pending != nil && e.Observed && e.Candidate.Config.SourceTypePriority() >= pending.Observation.Priority {
		r.cancelDeferredSource()
		if r.SearchClosed {
			r.Wake = nil
		}
	}
	if r.Scope == candidateSourceAlternatives && e.Candidate.Config.SourceType() != confgroup.TypeDyncfg {
		r.Cursor = observeCandidate(e)
	}
	d.Decision.Binding = r.Binding
	d.Decision.Remove = !listed
	return nil
}

func (r *candidateRecord) grantRecovery(key candidateKey) (*candidateEntry, error) {
	entry := r.editEntry(key)
	if entry == nil || entry.TrustRevoked {
		return nil, errors.New("job output: candidate trust has been withdrawn")
	}
	entry.Admitted = true
	entry.GrantIntent = r.Intent
	r.admitSource(entry)
	return entry, nil
}

func (c *candidateController) admitOutcome(d *candidateDelta, key candidateKey, health dyncfg.Status, listed, sourceReplacement bool) error {
	if binding := d.after.Binding; binding != nil && binding.Key != key && !sourceReplacement {
		// A trial retains recovery authority without replacing the public job.
		_, err := d.after.grantRecovery(key)
		return err
	}
	return c.admit(d, key, health, listed)
}

func (c *candidateController) prepareEnable(name string, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	r := d.after
	reconciled := c.reconcileWork(d)
	if r.Binding == nil {
		return nil, errors.New("job output: candidate enable has no admitted binding")
	}
	if r.Enablement == candidateEnabled {
		d.Decision.Ignored = !reconciled
		return d, nil
	}
	intent, err := c.next()
	if err != nil {
		return nil, err
	}
	c.revoke(r)
	d.Decision.Revoke = true
	r.Intent = intent
	r.Enablement = candidateEnabled
	r.SearchClosed = false
	r.Phase = candidateDormant
	r.Scope = candidateSourceAlternatives
	r.pruneRecoveryGrants()
	if r.Binding.Config.SourceType() == confgroup.TypeDyncfg {
		r.Scope = candidateExactConfig
	}
	for _, e := range r.entries() {
		e.Initial = true
		e.resetRetry()
	}
	if err := c.admit(d, r.Binding.Key, dyncfg.StatusAccepted, r.Binding.Listed); err != nil {
		return nil, err
	}
	// Re-resolve an unaccepted replacement interrupted by DISABLE.
	choice := candidateSourceChoice(r)
	if choice != nil && choice.Member != nil && choice.Observation.Key != r.Binding.Key && !r.entry(r.Binding.Key).Observed && !candidateSourceBlocked(r, r.Binding.Key) {
		r.Cursor = nil
		return d, c.reconcileSource(d, now)
	}
	return d, c.progress(d, now)
}

func (c *candidateController) prepareDisable(name string) (delta *candidateDelta, err error) {
	defer finalizeCandidateDelta(&delta)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	intent, err := c.next()
	if err != nil {
		return nil, err
	}
	c.revoke(d.after)
	d.after.Intent = intent
	d.after.Enablement = candidateDisabled
	d.after.Phase = candidateDormant
	d.Decision.Revoke = true
	if d.after.Binding != nil {
		binding := *d.after.Binding
		binding.Health = dyncfg.StatusDisabled
		d.after.Binding = &binding
		d.Decision.Binding = &binding
	}
	return d, nil
}

func (c *candidateController) prepareRemove(name string, now int64) (*candidateDelta, error) {
	d, err := c.prepareDisable(name)
	if err != nil {
		return nil, err
	}
	if d.after.Binding != nil && d.after.Binding.Config.SourceType() == confgroup.TypeDyncfg {
		d.after.removeEntry(d.after.Binding.Key)
	}
	d.after.Binding = nil
	d.Decision.Binding = nil
	d.Decision.Remove = true
	// Cursor deliberately survives removal of a DynCfg override (#23302)
	// while the same job still has a discovered source.
	d.after.Restore = candidateRestore{revision: d.after.Restore.revision}
	if len(d.after.Inventory.Sources) == 0 {
		d.withdrawIdentity()
	}
	return c.resolveAfterRemoval(d, now)
}

func (c *candidateController) resolveAfterRemoval(d *candidateDelta, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	if c.admitSoleJob(d) {
		return d, c.reconcileSource(d, now)
	}
	return d, nil
}

// prepareExact is used at an interactive acceptance boundary, after preflight.
// A failed/rejected preflight must not call it.
func (c *candidateController) prepareExact(config confgroup.Config, enabled bool, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	if config == nil {
		return nil, errors.New("job output: nil exact candidate")
	}
	cloned, err := config.Clone()
	if err != nil {
		return nil, err
	}
	d, err := c.prepare(config.FullName())
	if err != nil {
		return nil, err
	}
	r := d.after
	if r.conflictsWith(configIdentity(cloned)) {
		return nil, errors.New("job output: exact candidate conflicts with another job")
	}
	r.Identity = configIdentity(cloned)
	r.ownEntries()
	key := candidateKey{Source: cloned.Source(), UID: cloned.UID(), Pipeline: cloned.DiscoveryPipelineID()}
	found := false
	if r.Binding != nil && r.Binding.Config.UID() == cloned.UID() && r.Binding.Config.DiscoveryPipelineID() == cloned.DiscoveryPipelineID() {
		key = r.Binding.Key
		found = true
	} else {
		for existing := range r.entries() {
			if existing.UID == cloned.UID() && existing.Pipeline == cloned.DiscoveryPipelineID() {
				key = existing
				found = true
				break
			}
		}
	}
	if !found {
		incarnation, err := c.next()
		if err != nil {
			return nil, err
		}
		key.Incarnation = incarnation
	}
	intent, err := c.next()
	if err != nil {
		return nil, err
	}
	c.revoke(r)
	d.Decision.Revoke = true
	r.Intent = intent
	r.Scope = candidateExactConfig
	r.SearchClosed = false
	r.Phase = candidateDormant
	r.Enablement = candidatePassive
	// Exact operations pin execution without deleting the observed inventory or
	// other source-admission grants. A later disable/enable transition reopens that scope.
	for oldKey, old := range r.entries() {
		if oldKey != key && !old.SourceOwned && old.Candidate.Config.SourceType() == confgroup.TypeDyncfg {
			r.removeEntry(oldKey)
		}
	}
	entry := r.entry(key)
	if entry == nil {
		entry = &candidateEntry{Candidate: DiscoveredJobCandidate{Config: cloned, Source: key.Source, Incarnation: key.Incarnation}, Key: key, SourceLifetime: r.Inventory.Sources[key.Source]}
		entry.Observed = cloned.SourceType() == confgroup.TypeDyncfg || r.Inventory.Version == 0
		r.setEntry(key, entry)
	}
	entry.Admitted = true
	entry.Initial = true
	entry.resetRetry()

	if err := c.admit(d, key, dyncfg.StatusAccepted, true); err != nil {
		return nil, err
	}
	if enabled {
		r.Enablement = candidateEnabled
		err = c.progress(d, now)
	}
	return d, err
}

func (c *candidateController) prepareOutcome(name string, token candidateWorkToken, outcome candidateOutcome, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	r := d.after
	if !c.validRecord(r, token) {
		d.Decision.Ignored = true
		return d, nil
	}
	d.resolution = outcome.Ownership
	d.outcome = true
	tentative := r.Proposal != nil && r.Proposal.Token == token
	previousBinding := r.Binding
	work := r.Active
	if tentative {
		work = r.Proposal
	}
	if r.FrameworkBlocked && !tentative {
		d.Decision.Ignored = true
		return d, nil
	}
	// Inventory already consumed the permission withdrawal. Execution only
	// classifies a metadata-valid replacement's failed literal preparation.
	if outcome.Kind == candidateRejected && r.TrustWithdrawal != nil && work.Config.SourceType() == confgroup.TypeDiscovered &&
		!work.Config.TrustDiscoveredTargets() && work.Config.DiscoveryPipelineID() == r.TrustWithdrawal.Key.Pipeline {
		outcome.Kind = candidateSourceRevoked
		outcome.Listed = true
	}
	if outcome.Kind == candidateRejected {
		r.editEntry(token.Candidate).Rejected = true
		r.tierDirty = true
		c.reconcileWork(d)
		if tentative {
			r.Cursor = nil
			if r.Binding != nil {
				if old := r.entry(r.Binding.Key); old != nil {
					r.Cursor = observeCandidate(old)
				}
			}
		}
		// Invalid competitors do not reset the predecessor's pass or deadlines.
		return d, c.reconcileSource(d, now)
	}
	if outcome.Kind == candidateWaiting && !outcome.AdmitWaiting {
		if !tentative {
			r.Phase, r.OwnershipWait, r.WaitToken = candidateWaitingPhase, outcome.OwnershipWait, token
		}
		return d, nil
	}
	if tentative {
		// Readiness closed only the predecessor's alternative search. A genuine
		// source replacement opens a fresh initial pass when it is admitted.
		if r.SearchClosed {
			r.pruneRecoveryGrants()
			for _, entry := range r.entries() {
				entry.Initial = true
				entry.clearRetry()
			}
		}
		r.Proposal = nil
		r.Active = work
		r.Intent = token.Intent
		r.Enablement = candidateEnabled
		r.Scope = candidateSourceAlternatives
		if work.Config.SourceType() == confgroup.TypeDyncfg {
			r.Scope = candidateExactConfig
		}
		r.SearchClosed = false
		r.FrameworkBlocked = false
		r.Manual = candidateManualNone
		r.Block = candidateBlockQuarantined
		r.Wake = nil
		d.Decision.Wake = nil
		work.Tentative = false
		work.Predecessor = 0
		r.Pass = nil
		r.PassCursor = 0
		r.Cursor = observeCandidate(r.entry(work.Token.Candidate))
	}
	e := r.editEntry(token.Candidate)
	e.Initial = false
	e.clearRetry()
	e.retainMinimum(outcome.Retry.notBefore)
	switch outcome.Kind {
	case candidateWaiting:
		if err := c.admitOutcome(d, e.Key, dyncfg.StatusAccepted, true, tentative); err != nil {
			return nil, err
		}
		r.Phase, r.OwnershipWait, r.WaitToken = candidateWaitingPhase, outcome.OwnershipWait, token
		return d, nil
	case candidateSourceRevoked, candidateAdmittedInvalid:
		reason, listed := candidateManualSourceRevoked, outcome.Listed
		if outcome.Kind == candidateAdmittedInvalid {
			if previousBinding == nil || previousBinding.Key != e.Key {
				return nil, errors.New("job output: invalid admitted candidate does not own binding")
			}
			reason = candidateManualPreparationInvalid
			listed = previousBinding.Listed
		} else {
			if previousBinding != nil && previousBinding.Key != e.Key {
				r.removeEntry(previousBinding.Key)
			}
			r.Proposal = nil
			r.SearchClosed = false
		}
		if err := c.admit(d, e.Key, dyncfg.StatusFailed, listed); err != nil {
			return nil, err
		}
		r.Active = nil
		r.Pass = nil
		r.PassCursor = 0
		r.Wake = nil
		r.FrameworkBlocked = false
		r.Manual = reason
		r.Phase = candidateFailedManual
		d.Decision.Work = nil
		d.Decision.Wake = nil
		// An existing source successor owns a distinct proposed intent; failing
		// preparation of its predecessor does not cancel that successor's worker.
		d.Decision.Revoke = r.Proposal == nil
		return d, nil
	case candidateFrameworkBlocked:
		health, listed := dyncfg.StatusFailed, outcome.Listed
		if outcome.Block == candidateBlockAcceptedWait && !outcome.AfterReady && !r.SearchClosed {
			health = dyncfg.StatusAccepted
			listed = true
		}
		if err := c.admitOutcome(d, e.Key, health, listed, tentative); err != nil {
			return nil, err
		}
		r.Wake = nil
		d.Decision.Wake = nil
		if outcome.AfterReady || r.SearchClosed {
			r.Active = nil
			c.closeSearch(r, e.Key)
			r.Phase = candidateFailedManual
			return d, nil
		}
		r.FrameworkBlocked = true
		r.Block = outcome.Block
		r.Phase = candidateBlocked
		if outcome.Block == candidateBlockAcceptedWait {
			r.Phase, r.OwnershipWait, r.WaitToken = candidateWaitingPhase, false, token
		}
		if outcome.Block == candidateBlockFailedRetry && outcome.Retry.cadence > 0 {
			e.setRetry(outcome.Retry, now)
			if err := c.reconcileWake(d, e.retryWake(now, c.wallNow()), true); err != nil {
				return nil, err
			}
		}
	case candidateAdmitted:
		if err := c.admit(d, e.Key, dyncfg.StatusAccepted, true); err != nil {
			return nil, err
		}
		r.Phase = candidateStarting
	case candidateFailed:
		if err := c.admitOutcome(d, e.Key, dyncfg.StatusFailed, outcome.Listed, tentative); err != nil {
			return nil, err
		}
		r.Active = nil
		if outcome.AfterReady || r.SearchClosed {
			c.closeSearch(r, e.Key)
			r.Phase = candidateFailedManual
			return d, nil
		}
		if outcome.Retry.cadence > 0 {
			e.setRetry(outcome.Retry, now)
		}
		r.Phase = candidateDormant
		return d, c.progress(d, now)
	default:
		return nil, errors.New("job output: invalid candidate outcome")
	}
	return d, nil
}

func (c *candidateController) prepareReady(name string, token candidateWorkToken) (delta *candidateDelta, err error) {
	defer finalizeCandidateDelta(&delta)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	r := d.after
	if !c.validRecord(r, token) || r.FrameworkBlocked || r.Active == nil || r.Active.Token != token {
		d.Decision.Ignored = true
		return d, nil
	}
	c.closeSearch(r, token.Candidate)
	r.Phase = candidateRunning
	if err := c.admit(d, token.Candidate, dyncfg.StatusRunning, true); err != nil {
		return nil, err
	}
	return d, nil
}

func (c *candidateController) closeSearch(r *candidateRecord, selected candidateKey) {
	if r.SearchClosed {
		return
	}
	r.SearchClosed = true
	r.Pass = nil
	r.PassCursor = 0
	if r.DeferredSource == nil {
		r.Wake = nil
	}
	// Runtime settlement may call this on the kernel loop. The intent cut
	// revokes historical sibling recovery without cloning or scanning entries.
	r.grantCut = r.Intent
	r.grantSelected = selected
	r.tierDirty = true
}

func (c *candidateController) prepareWake(name string, token candidateWakeToken, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	r := d.after
	if r.Wake == nil || r.Wake.Token != token || token.Run != c.run || token.Intent != r.Intent || r.Wake.Due > now {
		d.Decision.Ignored = true
		return d, nil
	}
	c.reconcileWork(d)
	r.Wake = nil
	d.Decision.Wake = nil
	if r.DeferredSource != nil {
		if err := c.arbitrateSource(d); err != nil {
			return nil, err
		}
		if d.Decision.Work != nil {
			return d, nil
		}
	}
	if r.FrameworkBlocked {
		if r.executionOwner() != r.Active {
			return d, nil
		}
		if r.Block != candidateBlockFailedRetry || r.Active == nil {
			return d, nil
		}
		return d, c.resumeCandidate(d, r.Active, now)
	}
	return d, c.progress(d, now)
}

// prepareRearm prepares the record of a job whose claim was resolved from a
// vnode reshared since. A build in flight or an installed job decides its
// own claim, and a waiting activation declares its vnode as a dependency, so
// the vnode's notification wakes it to build again: nothing changes. A job
// in automatic retry backoff builds now: the retries it pursues are due (a
// masked source keeps its deadline), and progress starts the work as a due
// wake would, still gated by the provider's minimum delay. Any other record, blocked or dormant, commits as it is, so its
// claim derivation turns the stale claim dormant; its block and wake stay.
func (c *candidateController) prepareRearm(name string, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	r := d.after
	switch r.Phase {
	case candidatePreparing, candidateStarting, candidateRunning, candidateWaitingPhase:
		d.Decision.Ignored = true
		return d, nil
	case candidateRetryWait:
		var due []candidateKey
		tier := r.recoveryTier()
		for key, e := range r.entries() {
			if e.HasDue && e.Due > now && r.recoveryEligible(key, tier) {
				due = append(due, key)
			}
		}
		for _, key := range due {
			r.editEntry(key).Due = now
		}
		c.reconcileWork(d)
		r.Wake = nil
		d.Decision.Wake = nil
		return d, c.progress(d, now)
	}
	return d, nil
}

// prepareResume is an acknowledged recovery after execution was physically cut.
// Only the selected role may replace the executor; a predecessor waits for its
// proposal to resolve. Duplicate resumes are stale.
func (c *candidateController) prepareResume(name string, token candidateWorkToken, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	d, err := c.prepare(name)
	if err != nil {
		return nil, err
	}
	r := d.after
	work := r.executionOwner()
	if work == nil || work.Token != token || !c.validRecord(r, token) {
		d.Decision.Ignored = true
		return d, nil
	}
	if r.FrameworkBlocked && work == r.Active {
		entry := r.entry(token.Candidate)
		if r.Block == candidateBlockQuarantined || r.Block == candidateBlockFailedRetry && (!entry.HasDue || entry.Due > now) {
			d.Decision.Ignored = true
			return d, nil
		}
	}
	return d, c.resumeCandidate(d, work, now)
}

func (c *candidateController) resumeCandidate(d *candidateDelta, work *candidateWork, now int64) error {
	r := d.after
	if r.FrameworkBlocked && work == r.Active && r.Block == candidateBlockFailedRetry {
		e := r.entry(work.Token.Candidate)
		wallNow := c.wallNow()
		if !e.retryReady(now, wallNow) {
			return c.reconcileWake(d, e.retryWake(now, wallNow), e.HasDue)
		}
		r.editEntry(e.Key).consumeMinimum()
	}
	attempt, err := c.next()
	if err != nil {
		return err
	}
	work.Token.Attempt = attempt
	if r.FrameworkBlocked && work == r.Active {
		r.FrameworkBlocked = false
		r.Block = candidateBlockQuarantined
		r.Wake = nil
		r.Phase = candidatePreparing
		d.Decision.Wake = nil
		e := r.editEntry(work.Token.Candidate)
		e.clearRetry()
		if err := c.admitOutcome(d, e.Key, dyncfg.StatusAccepted, true, false); err != nil {
			return err
		}
	}
	d.Decision.Work = work
	return nil
}

func (c *candidateController) progress(d *candidateDelta, now int64) error {
	c.reconcileWork(d)
	r := d.after
	wallNow := c.wallNow()
	if !r.recoveryOpen() {
		return c.reconcileWake(d, 0, false)
	}
	if r.Active != nil || r.Proposal != nil {
		d.Decision.Wake = r.Wake
		return nil
	}
	tier := r.recoveryTier()
	for {
		for r.PassCursor < len(r.Pass) {
			key := r.Pass[r.PassCursor]
			r.PassCursor++
			if !r.recoveryEligible(key, tier) {
				continue
			}
			e := r.editEntry(key)
			if !e.providerReady(wallNow) || !e.Initial && e.HasDue && !e.retryReady(now, wallNow) {
				continue
			}
			retrying := !e.Initial && e.HasDue
			attempt, err := c.next()
			if err != nil {
				return err
			}
			work := &candidateWork{Token: candidateWorkToken{Run: c.run, Intent: r.Intent, Attempt: attempt, Candidate: key}, Config: e.Candidate.Config}
			r.Active = work
			r.Wake = nil
			r.Phase = candidatePreparing
			e.Initial = false
			e.clearRetry()
			e.consumeMinimum()
			d.Decision.Work = work
			d.Decision.Wake = nil
			// A retry of the admitted binding re-enters Accepted before slow
			// preparation. A different sibling acquires exposure only on admission.
			if retrying && r.Binding != nil && r.Binding.Key == key {
				if err := c.admit(d, key, dyncfg.StatusAccepted, r.Binding.Listed); err != nil {
					return err
				}
			}
			return nil
		}
		var initial, due []candidateKey
		var earliest int64
		hasFuture := false
		for key, e := range r.entries() {
			if !r.recoveryEligible(key, tier) {
				continue
			}
			if e.Initial && e.providerReady(wallNow) {
				initial = append(initial, key)
			} else if e.retryReady(now, wallNow) {
				due = append(due, key)
			} else if e.Initial || e.HasDue {
				wake := e.providerWake(now, wallNow)
				if !e.Initial {
					wake = e.retryWake(now, wallNow)
				}
				if !hasFuture || wake < earliest {
					earliest = wake
					hasFuture = true
				}
			}
		}
		order := func(a, b candidateKey) int {
			if r.Binding != nil {
				if a == r.Binding.Key {
					return -1
				}
				if b == r.Binding.Key {
					return 1
				}
			}
			return compareCandidateKeys(a, b)
		}
		slices.SortFunc(initial, order)
		slices.SortFunc(due, order)
		r.Pass = append(initial, due...)
		r.PassCursor = 0
		if len(r.Pass) > 0 {
			continue
		}
		if hasFuture {
			r.Phase = candidateRetryWait
		} else {
			r.Phase = candidateFailedManual
		}
		return c.reconcileWake(d, earliest, hasFuture)
	}
}

func (r *candidateRecord) recoveryOpen() bool {
	return r.Enablement == candidateEnabled && !r.SearchClosed && r.Manual == candidateManualNone
}

// recoveryTier is the source priority whose entries the record retries
// (recoveryEligible).
func (r *candidateRecord) recoveryTier() int {
	if r.Scope == candidateSourceAlternatives && r.tierDirty {
		r.owningTier = -1
		for _, entry := range r.entries() {
			if entry.SourceOwned && candidateAuthorized(r, entry.Key) && !entry.Rejected && entry.Candidate.Config.SourceTypePriority() > r.owningTier {
				r.owningTier = entry.Candidate.Config.SourceTypePriority()
			}
		}
		r.tierDirty = false
	}
	if r.DeferredSource != nil && r.Binding != nil {
		return r.Binding.Config.SourceTypePriority()
	}
	return r.owningTier
}

func (r *candidateRecord) recoveryEligible(key candidateKey, tier int) bool {
	e := r.entry(key)
	if e == nil || e.Rejected || !candidateAuthorized(r, key) {
		return false
	}
	if r.Scope == candidateExactConfig {
		return r.Binding != nil && key == r.Binding.Key
	}
	return e.SourceOwned && e.Candidate.Config.SourceTypePriority() == tier
}

// A tentative higher source does not own its predecessor's retry scope. This
// population scan runs during source reconciliation, never on a consumed wake
// or readiness settlement, and cannot start a second executor.
func (c *candidateController) reconcileProposalWake(d *candidateDelta, now int64) error {
	r := d.after
	if !r.recoveryOpen() || r.Proposal == nil || r.Active != nil || r.Binding == nil {
		return nil
	}
	tier := r.Binding.Config.SourceTypePriority()
	var earliest int64
	hasDue := false
	wallNow := c.wallNow()
	for key, entry := range r.entries() {
		if entry.HasDue && r.recoveryEligible(key, tier) {
			if wake := entry.retryWake(now, wallNow); !hasDue || wake < earliest {
				earliest = wake
				hasDue = true
			}
		}
	}
	// Once the heap consumes a due capability, retain the candidate's deadline
	// facts without rearming it while the proposal still prevents execution.
	if hasDue && earliest <= now && r.Wake == nil {
		return nil
	}
	return c.reconcileWake(d, earliest, hasDue)
}

func (c *candidateController) reconcileWake(d *candidateDelta, due int64, scheduled bool) error {
	return c.installWake(d, due, scheduled, false)
}

func (c *candidateController) installWake(d *candidateDelta, due int64, scheduled, source bool) error {
	r := d.after
	if !scheduled {
		r.Wake = nil
	} else if r.Wake == nil || r.Wake.Due != due {
		generation, err := c.next()
		if err != nil {
			return err
		}
		r.Wake = &candidateWake{Token: candidateWakeToken{Run: c.run, Intent: r.Intent, Schedule: generation}, Due: due}
	}
	if r.Wake != nil {
		r.Wake.Source = source
	}
	d.Decision.Wake = r.Wake
	return nil
}

func prepareCandidateRecord(source *candidateRecord) *candidateRecord {
	if source == nil {
		return &candidateRecord{Entries: make(map[candidateKey]*candidateEntry), sourceAdmissions: make(map[string]candidateSourceAdmission), tierDirty: true}
	}
	out := *source
	out.entryChanges = nil
	out.entriesOwned = false
	out.sourceChanges = nil
	out.sourcesOwned = false
	if source.Cursor != nil {
		observation := *source.Cursor
		out.Cursor = &observation
	}
	if source.TrustWithdrawal != nil {
		observation := *source.TrustWithdrawal
		out.TrustWithdrawal = &observation
	}
	if source.Binding != nil {
		binding := *source.Binding
		out.Binding = &binding
	}
	if source.DeferredSource != nil {
		pending := *source.DeferredSource
		out.DeferredSource = &pending
	}
	out.Active = cloneCandidateWork(source.Active)
	out.Proposal = cloneCandidateWork(source.Proposal)
	if source.Wake != nil {
		wake := *source.Wake
		out.Wake = &wake
	}
	return &out
}

func cloneCandidateWork(work *candidateWork) *candidateWork {
	if work == nil {
		return nil
	}
	copy := *work
	return &copy
}

func cloneCandidateRecord(source *candidateRecord) *candidateRecord {
	out := prepareCandidateRecord(source)
	if source == nil {
		return out
	}
	out.Entries = make(map[candidateKey]*candidateEntry, len(source.Entries))
	for key, entry := range source.entries() {
		copy := *entry
		out.Entries[key] = &copy
	}
	out.Pass = slices.Clone(source.Pass)
	out.sourceAdmissions = maps.Clone(source.sourceAdmissions)
	for key, admission := range source.sourceChanges {
		out.sourceAdmissions[key] = admission
	}
	return out
}

func (r *candidateRecord) entry(key candidateKey) *candidateEntry {
	if entry, changed := r.entryChanges[key]; changed {
		return entry
	}
	return r.Entries[key]
}

func (r *candidateRecord) editEntry(key candidateKey) *candidateEntry {
	entry := r.entry(key)
	if entry == nil || r.entriesOwned {
		return entry
	}
	if changed, ok := r.entryChanges[key]; ok {
		return changed
	}
	copy := *entry
	r.setEntry(key, &copy)
	return &copy
}

func (r *candidateRecord) setEntry(key candidateKey, entry *candidateEntry) {
	if r.entriesOwned {
		if entry == nil {
			delete(r.Entries, key)
		} else {
			r.Entries[key] = entry
		}
		return
	}
	if r.entryChanges == nil {
		r.entryChanges = make(map[candidateKey]*candidateEntry)
	}
	r.entryChanges[key] = entry
}

func (r *candidateRecord) removeEntry(key candidateKey) {
	r.setEntry(key, nil)
	r.tierDirty = true
}

func (r *candidateRecord) entries() iter.Seq2[candidateKey, *candidateEntry] {
	return func(yield func(candidateKey, *candidateEntry) bool) {
		for key, entry := range r.Entries {
			if changed, ok := r.entryChanges[key]; ok {
				entry = changed
			}
			if entry != nil && !yield(key, entry) {
				return
			}
		}
		for key, entry := range r.entryChanges {
			if _, exists := r.Entries[key]; !exists && entry != nil && !yield(key, entry) {
				return
			}
		}
	}
}

// Population changes are prepared off-loop and installed by one map swap.
func (r *candidateRecord) ownEntries() {
	if r.entriesOwned {
		return
	}
	owned := make(map[candidateKey]*candidateEntry, len(r.Entries)+len(r.entryChanges))
	for key, entry := range r.entries() {
		copy := *entry
		owned[key] = &copy
	}
	r.Entries = owned
	r.entryChanges = nil
	r.entriesOwned = true
	r.tierDirty = true
}

func (r *candidateRecord) sourceAdmission(source string, lifetime uint64) uint64 {
	admission, changed := r.sourceChanges[source]
	if !changed {
		admission = r.sourceAdmissions[source]
	}
	if admission.Lifetime != lifetime {
		return 0
	}
	return admission.IntroducedVersion
}

func (r *candidateRecord) admitSource(entry *candidateEntry) {
	// A retained retry does not accept a new source observation. Using today's
	// inventory version here would let an old retry revoke its own grant.
	if !entry.SourceOwned || !entry.Observed || entry.IntroducedVersion == 0 {
		return
	}
	if r.sourceAdmission(entry.Key.Source, entry.SourceLifetime) >= entry.IntroducedVersion {
		return
	}
	admission := candidateSourceAdmission{Lifetime: entry.SourceLifetime, IntroducedVersion: entry.IntroducedVersion}
	if r.sourcesOwned {
		r.sourceAdmissions[entry.Key.Source] = admission
	} else {
		if r.sourceChanges == nil {
			r.sourceChanges = make(map[string]candidateSourceAdmission)
		}
		r.sourceChanges[entry.Key.Source] = admission
	}
	// An ordinary pass member is at the cached owning tier and keeps that tier
	// authorized itself. A tentative tier-changing replacement needs re-arbitration.
	if entry.Candidate.Config.SourceTypePriority() != r.owningTier {
		r.tierDirty = true
	}
}

// Inventory work prepares a complete source view off-loop. True lifetime changes
// discard the old source cut independently of candidate and intent generations.
func (r *candidateRecord) prepareSourceAdmissions() {
	admissions := make(map[string]candidateSourceAdmission, len(r.Inventory.Sources))
	for source, lifetime := range r.Inventory.Sources {
		if version := r.sourceAdmission(source, lifetime); version != 0 {
			admissions[source] = candidateSourceAdmission{Lifetime: lifetime, IntroducedVersion: version}
		}
	}
	r.sourceAdmissions = admissions
	r.sourceChanges = nil
	r.sourcesOwned = true
}

// Permission changes are source facts, including when metadata prevents any
// executable proposal. Compare full inventories: ledger pruning is not a new
// source observation, and an unchanged opt-out must not revoke a later grant.
func candidateTrustWithdrawals(previous, next DiscoveredJobInventory) map[string]*sourceObservation {
	var seen map[candidateKey]struct{}
	var withdrawals map[string]*sourceObservation
	for _, candidate := range next.Candidates {
		config := candidate.Config
		pipeline := config.DiscoveryPipelineID()
		if config.SourceType() != confgroup.TypeDiscovered || config.TrustDiscoveredTargets() || pipeline == "" {
			continue
		}
		if seen == nil {
			seen = make(map[candidateKey]struct{}, len(previous.Candidates))
			for _, old := range previous.Candidates {
				seen[candidateIdentity(old)] = struct{}{}
			}
		}
		key := candidateIdentity(candidate)
		if _, present := seen[key]; present {
			continue
		}
		if withdrawals == nil {
			withdrawals = make(map[string]*sourceObservation)
		}
		withdrawals[pipeline] = &sourceObservation{Key: key, Priority: config.SourceTypePriority(), Lifetime: next.Sources[candidate.Source]}
	}
	return withdrawals
}

// Called after restoring complete observed membership and before pruning.
// Observed revoked entries remain as fences until their membership disappears.
func (r *candidateRecord) withdrawTrust(withdrawals map[string]*sourceObservation) bool {
	if len(withdrawals) == 0 {
		return false
	}
	withdrewBinding := false
	for key, entry := range r.entries() {
		config := entry.Candidate.Config
		withdrawal := withdrawals[config.DiscoveryPipelineID()]
		if withdrawal == nil || entry.TrustRevoked || config.SourceType() != confgroup.TypeDiscovered || !config.TrustDiscoveredTargets() {
			continue
		}
		entry.TrustRevoked = true
		entry.Admitted = false
		entry.GrantIntent = 0
		entry.clearRetry()
		if r.Binding != nil && r.Binding.Key == key {
			r.TrustWithdrawal = withdrawal
			withdrewBinding = true
		}
	}
	return withdrewBinding
}

// prepareDependentStop adopts config as an accepted job that a dependency
// change stops; the activation it starts is retained for the resumption. A
// job that waits for ownership keeps its wait: the new activation decides
// nothing before it resumes, and then asks the ownership gate again, so
// until it commits an outcome the record is the ownership wait it was.
func (c *candidateController) prepareDependentStop(config confgroup.Config, now int64) (*candidateDelta, error) {
	d, err := c.prepareAdoptExact(config, true, dyncfg.StatusAccepted, true, candidateRetryPolicy{}, now)
	if err != nil {
		return nil, err
	}
	before, after := d.before, d.after
	if before != nil && before.Phase == candidateWaitingPhase && before.OwnershipWait && after.Active != nil {
		after.Phase, after.OwnershipWait = candidateWaitingPhase, true
	}
	return d, nil
}

// prepareAdoptExact combines interactive acceptance and its health projection.
// The caller supplies a retained checked stage for Accepted work, so execution
// can continue under Work.Token without probing the submitted config twice.
func (c *candidateController) prepareAdoptExact(config confgroup.Config, enabled bool, health dyncfg.Status, listed bool, retry candidateRetryPolicy, now int64) (delta *candidateDelta, err error) {
	defer c.finalizeRetryDelta(&delta, &err, now)
	d, err := c.prepareExact(config, false, now)
	if err != nil {
		return nil, err
	}
	r := d.after
	r.Binding.Health = health
	r.Binding.Listed = listed
	d.Decision.Binding = r.Binding
	d.Decision.Remove = !listed
	if health == dyncfg.StatusDisabled {
		r.Enablement = candidateDisabled
		return d, nil
	}
	if !enabled {
		return d, nil
	}
	r.Enablement = candidateEnabled
	e := r.entry(r.Binding.Key)
	switch health {
	case dyncfg.StatusRunning:
		c.closeSearch(r, e.Key)
		r.Phase = candidateRunning
	case dyncfg.StatusFailed:
		e.Initial = false
		if retry.cadence > 0 {
			e.setRetry(retry, now)
		}
		if err = c.progress(d, now); err != nil {
			return nil, err
		}
	case dyncfg.StatusAccepted:
		if err = c.progress(d, now); err != nil {
			return nil, err
		}
		r.Phase = candidateStarting
	default:
		return nil, errors.New("job output: invalid exact candidate health")
	}
	return d, nil
}
