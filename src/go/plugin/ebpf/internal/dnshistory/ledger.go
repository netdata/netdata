// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	stateName    = "coverage.json"
	stateVersion = 2
	maxStateSize = 512 << 10
	maxIntervals = 512
	maxFileMarks = 512
)

var errInvalidLedger = errors.New("invalid DNS history coverage")

type ledger struct {
	CaptureLoss              captureLossHorizon       `json:"capture_loss,omitzero"`
	OverlappingLosses        []Interval               `json:"overlapping_losses,omitempty"`
	OlderLosses              []lossSummaryBucket      `json:"older_loss_summaries,omitempty"`
	Version                  int                      `json:"version"`
	Policy                   eventjournal.Policy      `json:"policy"`
	Intervals                []Interval               `json:"intervals,omitempty"`
	Files                    map[string]retentionMark `json:"files,omitempty"`
	Inventory                *retentionMark           `json:"inventory,omitempty"`
	ExpiredBefore            int64                    `json:"expired_before_usec,omitempty"`
	RetentionUncertainBefore int64                    `json:"retention_uncertain_before_usec,omitempty"`
	ClockAfter               int64                    `json:"clock_after_usec,omitempty"`
	OrderingUncertainThrough int64                    `json:"ordering_uncertain_through_usec,omitempty"`
	UnverifiedOrdering       bool                     `json:"unverified_ordering,omitempty"`
	InventoryIncomplete      bool                     `json:"inventory_incomplete,omitempty"`
	ClockBefore              int64                    `json:"clock_before_usec,omitempty"`
}

type retentionMark struct {
	ObservedMax         int64  `json:"observed_max_usec,omitempty"`
	UnmarkedObservedMax int64  `json:"unmarked_observed_max_usec,omitempty"`
	TailUsec            int64  `json:"tail_usec"`
	Rows                uint64 `json:"rows"`
}

func readLedger(dir string) (ledger, error) {
	file, err := safefile.ReadNoFollow(filepath.Join(dir, stateName), maxStateSize)
	if errors.Is(err, safefile.ErrTooLarge) {
		return ledger{}, fmt.Errorf("%w: %w", errInvalidLedger, err)
	}
	if err != nil {
		return ledger{}, err
	}
	var s ledger
	if err := json.Unmarshal(file, &s); err != nil {
		return ledger{}, fmt.Errorf("%w: unreadable", errInvalidLedger)
	}
	if (s.Version != 1 && s.Version != stateVersion) || !finitePolicy(s.Policy) ||
		len(s.Files) > maxFileMarks || len(s.Intervals) > maxIntervals ||
		len(s.OverlappingLosses) > maxIntervals || len(s.OlderLosses) > maxOlderLossSummaries {
		return ledger{}, fmt.Errorf("%w: unsupported format", errInvalidLedger)
	}
	var before int64
	for n := range s.Intervals {
		i := &s.Intervals[n]
		if i.AfterUsec < before || i.BeforeUsec <= i.AfterUsec {
			return ledger{}, fmt.Errorf("%w: invalid intervals", errInvalidLedger)
		}
		switch i.State {
		case StateVerified, StateDisabled, StateUnknown, StatePartial:
		default:
			return ledger{}, fmt.Errorf("%w: unsupported interval state", errInvalidLedger)
		}
		if i.Losses == (Losses{}) {
			// Earlier versions also stored bounds for the synced row count.
			i.clearLosses()
		}
		before = i.BeforeUsec
	}
	for _, evidence := range s.OverlappingLosses {
		if evidence.AfterUsec >= evidence.BeforeUsec || evidence.Losses == (Losses{}) {
			return ledger{}, fmt.Errorf("%w: invalid overlapping loss", errInvalidLedger)
		}
	}
	for _, bucket := range s.OlderLosses {
		if bucket.AfterUsec >= bucket.BeforeUsec || bucket.Losses == (Losses{}) || bucket.WidthUsec < 0 {
			return ledger{}, fmt.Errorf("%w: invalid older loss summary", errInvalidLedger)
		}
	}
	if s.CaptureLoss == (captureLossHorizon{}) {
		// Earlier ledgers recorded the loss counters without a durable
		// horizon. Restore the last possible pending window conservatively.
		for i := len(s.Intervals) - 1; i >= 0; i-- {
			evidence := s.Intervals[i]
			if horizon := evidence.Losses.missedStartHorizon(evidence.BeforeUsec); horizon != (captureLossHorizon{}) {
				s.CaptureLoss = horizon
				break
			}
		}
	}

	if s.Version == 1 {
		s.UnverifiedOrdering = s.UnverifiedOrdering || s.ClockBefore != 0
	}
	return s, nil
}

func (s *ledger) save(dir string) error {
	file, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(file) > maxStateSize {
		return errors.New("DNS history coverage exceeded its size bound")
	}
	mode := safefile.Mode{Perm: 0o600}
	if err := safefile.Replace(filepath.Join(dir, stateName), file, mode); err != nil {
		return err
	}
	return safefile.SyncDir(dir)
}

// A crash during atomic replacement can leave one package-owned temporary
// file. Remove such files under the process owner's exclusive lease.
func pruneLedgerTemps(dir string) error {
	files, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range files {
		name := entry.Name()
		if !strings.HasPrefix(name, stateName+".") || !strings.HasSuffix(name, ".tmp") ||
			!entry.Type().IsRegular() {
			continue
		}
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

func finitePolicy(policy eventjournal.Policy) bool {
	return policy.MaxSize > 0 && policy.MaxDuration > 0 && policy.RotationSize > 0
}

func defaultPolicy() eventjournal.Policy {
	age := DefaultMaxDuration.String()
	policy, _ := (eventjournal.RetentionConfig{MaxDuration: &age}).Policy(DefaultMaxSize)
	policy.RotationDuration = DefaultRotationDuration
	return policy
}

// addCheckpoint splits verified coverage at the carried-forward loss horizon.
func (s *ledger) addCheckpoint(i Interval) {
	after := max(i.AfterUsec, s.CaptureLoss.AfterUsec)
	before := min(i.BeforeUsec, s.CaptureLoss.BeforeUsec)
	if i.State != StateVerified || after >= before {
		s.add(i)
		return
	}
	s.add(Interval{AfterUsec: i.AfterUsec, BeforeUsec: after, State: i.State, Reason: i.Reason})
	s.add(Interval{AfterUsec: after, BeforeUsec: before, State: StatePartial, Reason: ReasonCaptureLossTail})
	i.AfterUsec = before
	s.add(i)
}

func (s *ledger) addOverlappingLoss(i Interval) {
	s.OverlappingLosses = s.appendRecent(s.OverlappingLosses, i)
}

func (s *ledger) add(i Interval) {
	if i.AfterUsec >= i.BeforeUsec {
		return
	}
	n := len(s.Intervals)
	if n > 0 {
		last := &s.Intervals[n-1]
		if i.AfterUsec < last.BeforeUsec {
			s.clockOverlap(i.AfterUsec, min(i.BeforeUsec, last.BeforeUsec))
			if i.Losses != (Losses{}) {
				// Keep the full checkpoint counters once before clipping.
				loss := i
				loss.PendingAfterUsec = 0
				s.addOverlappingLoss(loss)
				i.clearLosses()
			}
			if i.BeforeUsec <= last.BeforeUsec {
				return
			}
			i.AfterUsec = last.BeforeUsec
		}
		if i.AfterUsec == last.BeforeUsec && i.State == last.State && i.Reason == last.Reason &&
			i.Losses == (Losses{}) && last.Losses == (Losses{}) &&
			i.PendingAfterUsec == 0 && last.PendingAfterUsec == 0 {
			last.BeforeUsec = i.BeforeUsec
			return
		}
	}
	s.Intervals = s.appendRecent(s.Intervals, i)
}

func (s *ledger) appendRecent(recent []Interval, i Interval) []Interval {
	if len(recent) == maxIntervals {
		s.summarizeLoss(recent[0])
		recent = slices.Delete(recent, 0, 1)
	}
	return append(recent, i)
}

func (s *ledger) prune(ageBefore int64) {
	// Row eviction ends coverage. A measured loss still describes its original
	// interval until that observation ages out or the exact history fills.
	s.Intervals = slices.DeleteFunc(s.Intervals, func(i Interval) bool {
		return i.BeforeUsec <= ageBefore || (i.BeforeUsec <= s.ExpiredBefore && i.Losses == (Losses{}))
	})
	s.OverlappingLosses = slices.DeleteFunc(s.OverlappingLosses, func(i Interval) bool { return i.BeforeUsec <= ageBefore })
	s.OlderLosses = slices.DeleteFunc(s.OlderLosses, func(i lossSummaryBucket) bool { return i.BeforeUsec <= ageBefore })
}

func (s *ledger) clockOverlap(after, before int64) bool {
	if after >= before {
		return false
	}
	oldAfter, oldBefore := s.ClockAfter, s.ClockBefore
	if s.ClockAfter == 0 || after < s.ClockAfter {
		s.ClockAfter = after
	}
	s.ClockBefore = max(s.ClockBefore, before)
	return s.ClockAfter != oldAfter || s.ClockBefore != oldBefore
}
