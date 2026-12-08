// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"fmt"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func (w *worker) refresh() {
	if w.writer == nil {
		return
	}
	inventory, err := w.writer.RetentionInventory()
	if err != nil {
		w.writerFailed()
		return
	}
	w.store.observeQueryFiles(inventory.Files)
	w.synced += w.pending
	w.pending = 0

	now := w.store.now().UnixMicro()
	sample := sampleInventory(inventory, now, &w.state)
	w.reconcileInventory(sample)
	w.store.confirmJournalCursor(uint64(sample.retained.LastJournalUsec))
}

func (w *worker) reconcileInventory(sample inventorySample) {
	retained := sample.retained
	previous := w.state.Inventory
	var previouslyRetained, removed uint64
	appended := sample.appended
	var usec, uncertainUsec int64
	for id, mark := range w.state.Files {
		previouslyRetained += mark.Rows
		current := sample.marks[id]
		switch {
		case current.Rows > mark.Rows:
			// The sample already counted growth beyond the saved journal tail.
			if previous == nil || previous.TailUsec <= 0 || current.TailUsec <= previous.TailUsec {
				appended += current.Rows - mark.Rows
			}
		case !sample.incomplete && current.Rows < mark.Rows:
			removed += mark.Rows - current.Rows
			if mark.ObservedMax > 0 {
				usec = max(usec, mark.ObservedMax)
			} else {
				uncertainUsec = max(uncertainUsec, mark.TailUsec)
			}
		}
	}
	previousTotalKnown := !w.state.InventoryIncomplete
	if previous != nil {
		previousTotalKnown = true
		previouslyRetained = previous.Rows
		if retained.LastJournalUsec > previous.TailUsec {
			// The new tail proves at least one append, even if its file
			// was unmarked and it only replaced a row that was deleted.
			appended = max(appended, 1)
		}
	} else if !previousTotalKnown {
		// Old incomplete ledgers have no total or bounds for unmarked
		// files. A complete sample cannot restore their prior proof.
		uncertainUsec = max(uncertainUsec, latestEvidence(w.state.Intervals)-1)
	}
	expected := previouslyRetained + w.synced
	accounted := retained.Rows + removed
	orderingUnverified := expected < accounted || appended > w.synced
	// Observed appends may be among the synced writes. Count the larger
	// lower bound so a recovered append cannot conceal a missing row.
	missingRows := previousTotalKnown && previouslyRetained+max(w.synced, appended) > accounted
	// A spanning file with no prior mark has an unknown append count.
	// Even balanced totals cannot verify the other unmarked files.
	if missingRows || sample.unmarkedGrowth {
		switch {
		case !sample.incomplete && !w.state.InventoryIncomplete:
			// With every prior file accounted for, only writes in this batch
			// can be missing. Ordered evictions remove a prefix of the stream.
			upper := w.batchLatest
			if retained.Rows > 0 && !orderingUnverified && !w.state.UnverifiedOrdering && w.state.OrderingUncertainThrough == 0 {
				upper = min(upper, retained.FirstJournalUsec-1)
			}
			usec = max(usec, upper)
		case !sample.incomplete && previous != nil && previous.UnmarkedObservedMax > 0:
			upper := previous.UnmarkedObservedMax
			if retained.Rows == 0 || retained.FirstObservedUsec > upper ||
				(retained.LastObservedUsec > 0 && retained.LastObservedUsec < upper) {
				// The saved maximum is outside the surviving observations, so
				// we know it was evicted even if the wall clock has stepped back.
				usec = max(usec, upper)
				uncertainUsec = max(uncertainUsec, w.batchLatest)
			} else {
				// An unmarked survivor may have contributed the saved maximum.
				uncertainUsec = max(uncertainUsec, upper, w.batchLatest)
			}
		default:
			// Journal time bounds observations in older ledgers and in files
			// without a mark, but cannot identify which observations were lost.
			uncertainUsec = max(uncertainUsec, w.batchLatest)
			if previous != nil {
				uncertainUsec = max(uncertainUsec, previous.TailUsec)
			} else {
				for _, mark := range w.state.Files {
					uncertainUsec = max(uncertainUsec, mark.TailUsec)
				}
			}
		}
	}
	if usec > 0 {
		w.state.ExpiredBefore = max(w.state.ExpiredBefore, usec+1)
	}
	if uncertainUsec >= w.state.ExpiredBefore && uncertainUsec > 0 {
		// Only invalidate existing coverage. Physical cursors can run ahead
		// of the clock and must not extend uncertainty into fresh captures.
		before := latestEvidence(w.state.Intervals)
		if uncertainUsec < before {
			before = uncertainUsec + 1
		}
		w.state.RetentionUncertainBefore = max(w.state.RetentionUncertainBefore, before)
	}
	w.state.InventoryIncomplete = sample.incomplete
	if orderingUnverified {
		// A crash can leave rows beyond the last durable recorder checkpoint;
		// their source ordering has not been verified by this owner. An older
		// ledger without an inventory total only supplies its marked row count.
		w.state.UnverifiedOrdering = true
	}
	w.synced, w.batchLatest = 0, 0
	w.state.Files = sample.marks
	w.state.Inventory = &retentionMark{
		Rows: retained.Rows, TailUsec: retained.LastJournalUsec, UnmarkedObservedMax: sample.unmarkedObservedMax,
	}
	if !sample.incomplete {
		if w.state.UnverifiedOrdering {
			w.state.OrderingUncertainThrough = max(w.state.OrderingUncertainThrough, retained.LastJournalUsec)
			w.state.UnverifiedOrdering = false
		}
		if retained.Rows == 0 || retained.FirstJournalUsec > w.state.OrderingUncertainThrough {
			w.state.OrderingUncertainThrough = 0
		}
	}
	if sample.incomplete || w.state.UnverifiedOrdering || w.state.OrderingUncertainThrough != 0 {
		retained.FirstObservedUsec, retained.LastObservedUsec = 0, 0
	}
	w.retained = &retained
}

type inventorySample struct {
	retained            Retained
	marks               map[string]retentionMark
	unmarkedObservedMax int64
	appended            uint64
	unmarkedGrowth      bool
	incomplete          bool
}

func sampleInventory(inventory eventjournal.RetentionInventory, now int64, previous *ledger) inventorySample {
	sample := inventorySample{
		retained: Retained{Bytes: inventory.Bytes},
		marks:    make(map[string]retentionMark, min(maxFileMarks, len(inventory.Files))),
	}
	fileKey := func(file sdkjournal.RootRetentionFile) string {
		return fmt.Sprintf("%s:%d", file.SeqnumID, file.HeadSeqnum)
	}
	mark := func(file sdkjournal.RootRetentionFile, observed int64) {
		sample.marks[fileKey(file)] = retentionMark{TailUsec: int64(file.TailRealtime), Rows: file.Entries, ObservedMax: observed}
	}
	// A future-dated observation can survive after later physical files
	// expire. Mark these survivors first to keep them out of the unmarked bound.
	var futureMarked int
	if len(inventory.Files) > maxFileMarks && len(inventory.Observed) != 0 {
		for _, file := range inventory.Files {
			if len(sample.marks) == maxFileMarks {
				break
			}
			if observed := int64(inventory.Observed[file.Path].LatestUsec); file.Entries > 0 && observed > now {
				mark(file, observed)
				futureMarked++
			}
		}
	}

	var previousTail uint64
	if previous.Inventory != nil && previous.Inventory.TailUsec > 0 {
		previousTail = uint64(previous.Inventory.TailUsec)
	}
	var head, tail sdkjournal.RootRetentionFile
	observedKnown, unmarkedKnown := true, true
	for _, file := range inventory.Files {
		if file.Entries == 0 {
			continue
		}
		sample.retained.Rows += file.Entries
		if previousTail > 0 && file.TailRealtime > previousTail {
			if file.HeadRealtime > previousTail {
				// Every row is new, even if the earlier inventory was incomplete.
				sample.appended += file.Entries
			} else if mark, marked := previous.Files[fileKey(file)]; marked {
				if file.Entries > mark.Rows {
					sample.appended += file.Entries - mark.Rows
				}
			} else if previous.InventoryIncomplete {
				// A new tail proves at least one append into this unmarked file.
				sample.appended++
				sample.unmarkedGrowth = true
			}
		}
		if head.Entries == 0 || file.HeadRealtime < head.HeadRealtime {
			head = file
		}
		if tail.Entries == 0 || file.TailRealtime > tail.TailRealtime {
			tail = file
		}
		observations := inventory.Observed[file.Path]
		earliest, observed := int64(observations.EarliestUsec), int64(observations.LatestUsec)
		if earliest <= 0 || observed < earliest {
			observedKnown = false
		} else {
			if sample.retained.FirstObservedUsec == 0 || earliest < sample.retained.FirstObservedUsec {
				sample.retained.FirstObservedUsec = earliest
			}
			sample.retained.LastObservedUsec = max(sample.retained.LastObservedUsec, observed)
		}
		switch {
		case futureMarked > 0 && observed > now:
			futureMarked--
		case len(sample.marks) < maxFileMarks:
			mark(file, observed)
		default:
			sample.incomplete = true
			unmarkedKnown = unmarkedKnown && observed > 0
			sample.unmarkedObservedMax = max(sample.unmarkedObservedMax, observed)
		}
	}
	sample.retained.FirstJournalUsec = int64(head.HeadRealtime)
	sample.retained.LastJournalUsec = int64(tail.TailRealtime)
	if !observedKnown {
		sample.retained.FirstObservedUsec, sample.retained.LastObservedUsec = 0, 0
	}
	if !unmarkedKnown {
		sample.unmarkedObservedMax = 0
	}
	return sample
}
