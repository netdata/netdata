// SPDX-License-Identifier: GPL-3.0-or-later

package process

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

var scopeNames = [...]string{"app", "cgroup", "service"}
var eventNames = [...]string{"process_starts", "thread_starts", "task_exits", "task_releases", "failed_task_creations"}

type scopedRuntime struct {
	mu                                sync.Mutex
	reader                            native.ScopedReader
	feed                              *scopeFeed
	counts                            *scopedCounts
	warn                              func(string, ...any)
	lost, lostWitness, lostReleases   uint64
	reportedLoss, reportedWitnessLoss uint64
	appGap                            bool
	unreadable                        bool
	recovering                        bool
	recoveryEnd                       uint64
	witnessCount                      int
}

func (s *scopedRuntime) clearApps() {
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
	b, err := s.reader.Drain()
	if err != nil {
		if !s.unreadable {
			s.warn("reading scoped process events: %v", err)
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
		if e.Kind == native.ProcWitness {
			s.witnessCount++
		}
	}
	if s.recovering && b.Consumed >= s.recoveryEnd {
		s.endRecovery()
	}
	if len(s.counts.pending)+s.witnessCount > maxScopeEntries {
		s.warn("apps process classification scan exceeded %d pending observations; restarting app attribution", maxScopeEntries)
		s.clearApps()
		s.appGap = true
	}
	return b, nil
}

// Drain through the cursor sampled after receipt of the classification. Every
// preceding observation is then available even under continuous newer traffic.
func (s *scopedRuntime) syncEvents(ctx context.Context) bool {
	b, err := s.drain()
	fence := b.Produced
	for err == nil && b.Consumed < fence && ctx.Err() == nil {
		if len(b.Events) == 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(time.Millisecond):
			}
		}
		b, err = s.drain()
	}
	return err == nil && ctx.Err() == nil
}

func (s *scopedRuntime) classify(ctx context.Context, m classification) {
	complete := s.syncEvents(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.role == "cgroups" {
		s.counts.setCgroups(m.cgroups)
		return
	}
	if m.closed || m.readerTID != 0 {
		if complete && !s.appGap {
			s.counts.finishReader()
		}
		r := native.ProcReader{PIDNamespace: m.readerPIDNS, TID: m.readerTID}
		err := s.reader.SetWitnessReader(r)
		if err != nil {
			// A temporary setup error goes back to the feed, which logs it and
			// lets the publisher reconnect on its next collection.
			if m.armed == nil || errors.Is(err, errors.ErrUnsupported) {
				s.warn("cannot verify apps.plugin process classifications: %v", err)
			}
			r = native.ProcReader{}
		}
		s.counts.setReader(r)
		if m.armed != nil {
			m.armed <- err
		}
		s.witnessCount = 0
		s.appGap = false
		return
	}
	if !complete || s.appGap || s.recovering {
		s.clearApps()
		s.appGap = s.recovering
		return
	}
	s.counts.setApps(m.apps, m.end)
	s.witnessCount = 0
	for _, ws := range s.counts.witness {
		s.witnessCount += len(ws)
	}
}

func (s *scopedRuntime) run(ctx context.Context) error {
	defer s.feed.close()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m := <-s.feed.messages:
			s.classify(ctx, m)
		case <-ticker.C:
			// Yield to metadata and host sampling even during continuous forks.
			until := time.Now().Add(5 * time.Millisecond)
			for {
				b, err := s.drain()
				if err != nil || !b.More || len(b.Events) == 0 || time.Now().After(until) {
					break
				}
			}
		}
	}
	return ctx.Err()
}

func (c *Collector) observeScopes() {
	s := c.scoped
	if s.counts.cgroupOverflow {
		s.warn("process scope discovery exceeded %d directory IDs; unclassified cgroup rates may undercount", maxScopeEntries)
		s.counts.cgroupOverflow = false
	}
	// Report once per sampling interval, even if a sustained burst fills the
	// ring on every drain.
	if s.lost != s.reportedLoss || s.lostWitness != s.reportedWitnessLoss {
		s.warn("process scope capture failures: %d lifecycle, %d app identity; scoped rates may undercount", s.lost-s.reportedLoss, s.lostWitness-s.reportedWitnessLoss)
		s.reportedLoss, s.reportedWitnessLoss = s.lost, s.lostWitness
	}

	for key, t := range c.scoped.counts.series {
		if !t.active && t.outstanding == 0 && !t.dirty {
			delete(c.scoped.counts.series, key)
			continue
		}
		labels := make([]metrix.Label, 0, len(t.labels)+2)
		if key.class == application {
			labels = append(labels, metrix.Label{Key: "app_group", Value: key.name}, metrix.Label{Key: "app_id", Value: key.id})
		} else {
			for k, v := range t.labels {
				if k != "" && k != "scope_target" && k != "cgroup_id" {
					labels = append(labels, metrix.Label{Key: k, Value: v})
				}
			}
			labels = append(labels, metrix.Label{Key: "scope_target", Value: key.id}, metrix.Label{Key: "cgroup_id", Value: strconv.FormatUint(key.cgroupID, 10)})
		}
		set := c.meter.LabelSet(labels...)
		for i, n := range t.counts {
			if i == 4 && !c.ReportErrors {
				continue
			}
			c.scopedMetrics[key.class][i].ObserveTotal(metrix.SampleValue(n), set)
		}
		t.dirty = false
	}
}
