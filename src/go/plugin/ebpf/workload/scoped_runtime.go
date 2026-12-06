// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
)

// Bound temporary observations if the classification process stalls between
// its first packet and the end of its scan. Host counters remain independent.
const maxScopeEntries = 131072

type scopedRuntime struct {
	mu                                sync.Mutex
	reader                            Reader
	vfs                               *vfsScopes
	counts                            *scopedCounts
	warn                              func(string, ...any)
	job                               string
	observeLoss                       func()
	lost, lostWitness, lostReleases   uint64
	reportedLoss, reportedWitnessLoss uint64
	missedAppScans                    uint64
	missedCgroupUpdates               uint64
	appGap                            bool
	unreadable                        bool
	recovering                        bool
	recoveryEnd                       uint64
	witnessCount                      int
	witnessFailed                     bool
}

func (s *scopedRuntime) clearApps() {
	if s.vfs != nil {
		if err := s.vfs.clearApps(s.counts.apps); err != nil {
			s.warn("%v", err)
		}
	}
	s.counts.finishVerifiedReleases()
	s.counts.setReader(s.counts.reader)
	s.witnessCount = 0
}

// A release may have been lost for any outstanding exit. Keep the known pairs
// until all records already queued at the loss observation have been consumed.
func (s *scopedRuntime) endRecovery() {
	for _, p := range s.counts.exits {
		if p.app != nil {
			p.app.outstanding--
		}
		if p.cg != nil {
			p.cg.outstanding--
		}
	}
	clear(s.counts.exits)
	s.recovering = false
}

func (s *scopedRuntime) drain() (native.Batch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vfs != nil {
		return s.drainVFS()
	}
	b, err := s.reader.Drain()
	if err != nil {
		if !s.unreadable {
			s.warn("reading scoped %s events: %v", s.job, err)
			s.clearApps()
			s.appGap = true
		}
		s.unreadable = true
		return b, err
	}
	if b.ReleaseLoss != s.lostReleases || s.unreadable {
		s.lostReleases = b.ReleaseLoss
		s.recovering = true
		s.recoveryEnd = b.Produced
	}
	if b.Loss != s.lost || s.unreadable {
		s.lost = b.Loss
		s.clearApps()
		s.appGap = true
	}
	s.unreadable = false
	if b.WitnessLoss != s.lostWitness {
		s.lostWitness = b.WitnessLoss
		s.clearApps()
		s.appGap = true
	}
	for _, e := range b.Events {
		if s.appGap || s.recovering {
			if e.Kind != native.ProcWitness {
				s.counts.chargeCgroup(e, !s.recovering)
				if e.Kind == native.TaskRelease {
					s.counts.charge(e, nil, true)
				}
			}
			continue
		}
		s.counts.receive(e)
		if e.Kind == native.ProcWitness && e.Reader == s.counts.reader {
			s.witnessCount++
		}
	}
	if s.recovering && b.Consumed >= s.recoveryEnd {
		s.endRecovery()
	}
	if len(s.counts.pending)+s.witnessCount > maxScopeEntries {
		s.warn("apps classification scan for %s exceeded %d pending observations; restarting app attribution", s.job, maxScopeEntries)
		s.clearApps()
		s.appGap = true
	}
	return b, nil
}

func (s *scopedRuntime) drainVFS() (native.Batch, error) {
	batch, err := s.vfs.reader.Drain()
	if err != nil {
		if !s.unreadable {
			s.warn("reading scoped VFS witnesses: %v", err)
			s.clearApps()
			s.appGap = true
		}
		s.unreadable = true
		return batch.Batch, err
	}
	s.unreadable = false
	if batch.WitnessLoss != s.lostWitness {
		s.lostWitness = batch.WitnessLoss
		s.clearApps()
		s.appGap = true
	}
	if !s.appGap && s.counts.reader.TID != 0 {
		for _, w := range batch.Witnesses {
			e := w.Event
			if e.Kind == native.ProcWitness && e.Reader == s.counts.reader {
				s.vfs.witnesses[e.SubjectPID] = append(s.vfs.witnesses[e.SubjectPID], w)
				s.witnessCount++
			}
		}
	}
	if s.witnessCount > maxScopeEntries {
		s.warn("apps classification scan for VFS exceeded %d witnesses; restarting app attribution", maxScopeEntries)
		s.clearApps()
		s.appGap = true
	}
	return batch.Batch, nil
}

// Drain through the cursor sampled after receipt of the classification. Every
// preceding observation is then available even under continuous newer traffic.
func (s *scopedRuntime) syncEvents(ctx context.Context) bool {
	b, err := s.drain()
	fence := b.Produced
	lastConsumed := uint64(0)
	for err == nil && b.Consumed < fence && ctx.Err() == nil {
		if (s.vfs == nil && len(b.Events) == 0) || (s.vfs != nil && b.Consumed == lastConsumed) {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Millisecond):
			}
		}
		lastConsumed = b.Consumed
		b, err = s.drain()
	}
	return err == nil && ctx.Err() == nil
}

func (s *scopedRuntime) setCgroups(ctx context.Context, m *classification) {
	if s.vfs == nil {
		s.syncEvents(ctx)
	}
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.vfs != nil {
		if err := s.vfs.setCgroups(s.counts, m); err != nil {
			s.warn("%v", err)
		}
		return
	}
	if m.closed {
		s.counts.withdrawCgroups()
	} else {
		s.counts.setCgroups(m.cgroups)
	}
}

func (s *scopedRuntime) invalidateCgroups(missed uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missedCgroupUpdates += missed
	if s.vfs != nil {
		s.vfs.rebaseCgroups = true
	}
	s.counts.withdrawCgroups()
	// Discard unresolved observations across the gap. A previously verified
	// exit remains pinned to its original scope until its release.
	clear(s.counts.cgroups)
}

func (s *scopedRuntime) setWitnessReader(ctx context.Context, r native.ProcReader) error {
	s.syncEvents(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A coalesced disconnect gives no timestamp for the unverified tail
	// beyond the last applied scan. A release paired with a verified exit
	// still belongs to that exit's original scope.
	s.counts.finishVerifiedReleases()
	var err error
	if s.vfs != nil {
		err = s.vfs.reader.SetWitnessReader(r)
	} else {
		err = s.reader.SetWitnessReader(r)
	}
	if err != nil {
		if !s.witnessFailed {
			s.warn("cannot verify apps.plugin process classifications for %s: %v", s.job, err)
		}
		s.witnessFailed = true
		r = native.ProcReader{}
	} else if r.TID != 0 {
		s.witnessFailed = false
	}
	if s.vfs != nil {
		if err := s.vfs.clearApps(s.counts.apps); err != nil {
			s.warn("%v", err)
		}
	}
	s.counts.setReader(r)
	s.witnessCount = 0
	s.appGap = false
	return err
}

func (s *scopedRuntime) invalidateApps(missed uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missedAppScans += missed
	s.clearApps()
}

func (s *scopedRuntime) applyApps(ctx context.Context, scan *appClassification, missed uint64, partial bool) {
	complete := s.syncEvents(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.missedAppScans += missed
	if s.vfs != nil {
		s.applyVFSApps(scan, complete, missed, partial)
		return
	}
	if !complete || s.appGap || s.recovering {
		s.clearApps()
		s.appGap = s.recovering
		return
	}
	if missed != 0 {
		// A missed scan may have changed a known assignment. Keep the
		// verified release pairs and the observations after that scan.
		s.counts.clearAppAssignments()
		s.counts.previousEnd = scan.previousEnd
		s.counts.setApps(nil, scan.previousEnd)
	}
	m := scan.message
	if partial {
		// Still retire observations through this fence. Neither the rows nor
		// the events preceding it can be verified by a reader armed mid-scan.
		s.counts.previousEnd = m.end
		m.apps = nil
	}
	s.counts.setApps(m.apps, m.end)
	s.witnessCount = 0
	for _, ws := range s.counts.witness {
		s.witnessCount += len(ws)
	}
}

func (s *scopedRuntime) applyVFSApps(scan *appClassification, complete bool, missed uint64, partial bool) {
	v := s.vfs
	end := scan.message.end
	// The subscriber consumes this frame even if it cannot attribute I/O.
	// Older retired images need only wait for frames still to be processed.
	v.processedAppScanEnd = max(v.processedAppScanEnd, end)
	if !complete || s.appGap {
		s.clearApps()
		s.appGap = false
		return
	}
	if s.counts.reader.TID == 0 {
		return
	}
	if missed != 0 || partial {
		if err := v.resetAppAssignments(s.counts.apps); err != nil {
			s.warn("%v", err)
		}
		s.counts.clearAppAssignments()
		// Draining one frame can also deliver the witnesses for later frames.
		if partial {
			s.witnessCount = v.discardWitnessesThrough(end)
			return
		}
		v.discardWitnessesThrough(scan.previousEnd)
	}
	if err := v.setApps(s.counts, scan.message.apps, end); err != nil {
		s.warn("%v", err)
	}
	s.witnessCount = v.discardWitnessesThrough(end)
}

func (s *scopedRuntime) drainAvailable() {
	// Yield to metadata and host sampling even during continuous forks.
	until := time.Now().Add(5 * time.Millisecond)
	lastConsumed := uint64(0)
	for {
		b, err := s.drain()
		if err != nil || !b.More || time.Now().After(until) {
			return
		}
		if (s.vfs == nil && len(b.Events) == 0) || (s.vfs != nil && b.Consumed == lastConsumed) {
			return
		}
		lastConsumed = b.Consumed
	}
}

// Series is the cumulative activity associated with one published scope.
type Series struct {
	Class  ScopeClass
	Labels []metrix.Label
	totals eventTotals
}

func (s Series) Total(kind native.EventKind) uint64 {
	return s.totals[kind]
}

// TrackScopeLoss publishes the current kernel counters even when the ring reader
// falls behind. Collect serializes the map read with drains using the same scratch buffer.
func (sub *Subscription) TrackScopeLoss(meter metrix.SnapshotMeter, read func() (native.ScopeLoss, error)) {
	s := &sub.runtime
	s.mu.Lock()
	defer s.mu.Unlock()
	activity := meter.Counter("scope_activity_capture_failures")
	appIdentity := meter.Counter("scope_app_identity_capture_failures")
	var failed bool
	s.observeLoss = func() {
		loss, err := read()
		if err != nil {
			if !failed {
				s.warn("reading %s scope capture failure counters: %v", s.job, err)
			}
			failed = true
			return
		}
		failed = false
		activity.ObserveTotal(metrix.SampleValue(loss.Activity))
		appIdentity.ObserveTotal(metrix.SampleValue(loss.AppIdentity))
	}
}

// Collect serializes native host reads with scoped drains and observes the
// scoped totals only after a successful host read.
func (sub *Subscription) Collect(read func() error, observe func(Series)) error {
	return sub.collect(read, observe, false)
}

// CounterBaselineSamples is the number of zero samples to send on activation.
// After a long gap the Agent can reset a retained chart during the first
// sample. The second zero establishes the baseline for the next increase.
const CounterBaselineSamples = 2

// CollectWithBaselines publishes two zeros before each new scope's counts and
// repeats its last change once so the Agent can finish storing the interval.
func (sub *Subscription) CollectWithBaselines(read func() error, observe func(Series)) error {
	return sub.collect(read, observe, true)
}

func (sub *Subscription) collect(read func() error, observe func(Series), withBaselines bool) error {
	s := &sub.runtime
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := read(); err != nil {
		return err
	}
	if s.observeLoss != nil {
		s.observeLoss()
	}
	if s.vfs != nil {
		if err := s.vfs.reclaimApps(s.counts); err != nil {
			s.warn("%v", err)
		}
		read, err := s.vfs.readCgroups(s.counts)
		if err := errors.Join(err, s.vfs.reclaimCgroups(read.terminal)); err != nil {
			s.warn("%v", err)
		}
		s.vfs.reportFailures(s.warn)
	}
	if s.counts.cgroupOverflow {
		s.warn("%s scope discovery exceeded %d directory IDs; unclassified cgroup rates may undercount", s.job, maxScopeEntries)
		s.counts.cgroupOverflow = false
	}
	// Report once per sampling interval, even if a sustained burst fills the
	// ring on every drain.
	if s.lost != s.reportedLoss || s.lostWitness != s.reportedWitnessLoss {
		s.warn("%s scope capture failures: %d activity, %d app identity; scoped rates may undercount", s.job, s.lost-s.reportedLoss, s.lostWitness-s.reportedWitnessLoss)
		s.reportedLoss, s.reportedWitnessLoss = s.lost, s.lostWitness
	}
	if s.missedAppScans != 0 {
		s.warn("%s missed %d apps classification scans; app rates may undercount", s.job, s.missedAppScans)
		s.missedAppScans = 0
	}
	if s.missedCgroupUpdates != 0 {
		s.warn("%s missed %d cgroup classification updates; cgroup rates may undercount", s.job, s.missedCgroupUpdates)
		s.missedCgroupUpdates = 0
	}

	for key, t := range s.counts.series {
		if !t.active && t.outstanding == 0 && !t.dirty && !t.repeatTotal {
			delete(s.counts.series, key)
			continue
		}
		labels := make([]metrix.Label, 0, len(t.labels)+2)
		if key.class == Application {
			labels = append(labels, metrix.Label{Key: "app_group", Value: key.name}, metrix.Label{Key: "app_id", Value: key.id})
		} else {
			for k, v := range t.labels {
				if k != "" && k != "scope_target" && k != "cgroup_id" {
					labels = append(labels, metrix.Label{Key: k, Value: v})
				}
			}
			labels = append(labels, metrix.Label{Key: "scope_target", Value: key.id}, metrix.Label{Key: "cgroup_id", Value: strconv.FormatUint(key.cgroupID, 10)})
		}
		sample := Series{Class: key.class, Labels: labels}
		if withBaselines && t.baselineSamples < CounterBaselineSamples {
			t.baselineSamples++
		} else {
			sample.totals = t.counts
			t.repeatTotal = withBaselines && t.dirty
			t.dirty = false
		}
		observe(sample)
	}
	return nil
}
