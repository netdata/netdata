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
	sample := sampleInventory(inventory, now)
	w.reconcileInventory(sample, now)
}

func (w *worker) reconcileInventory(sample inventorySample, now int64) {
	retained := sample.retained
	var previouslyRetained, removed, appended uint64
	usec := int64(0)
	for id, previous := range w.state.Files {
		previouslyRetained += previous.Rows
		current := sample.marks[id]
		switch {
		case current.Rows > previous.Rows:
			appended += current.Rows - previous.Rows
		case !sample.incomplete && current.Rows < previous.Rows:
			removed += previous.Rows - current.Rows
			end := previous.ObservedMax
			if end == 0 {
				// An old physical cursor cannot expire observations captured
				// after this deletion was detected. Clock overlap is tracked
				// independently using the earlier capture evidence.
				end = min(previous.TailUsec, now-1)
			}
			usec = max(usec, end)
		}
	}
	previousTotalKnown := !w.state.InventoryIncomplete
	newTailWithoutWrites := false
	if previous := w.state.Inventory; previous != nil {
		previousTotalKnown = true
		previouslyRetained = previous.Rows
		// An eviction can hide an uncheckpointed append in the row total.
		newTailWithoutWrites = w.synced == 0 && retained.LastJournalUsec > previous.TailUsec
	}
	expected := previouslyRetained + w.synced
	accounted := retained.Rows + removed
	if previousTotalKnown && expected > accounted {
		// The remaining missing rows can come from the previously unmarked
		// files and from writes that were evicted before this sample.
		upper := int64(0)
		if !sample.incomplete {
			switch {
			case !w.state.InventoryIncomplete:
				upper = w.batchLatest
			case w.state.Inventory != nil && w.state.Inventory.UnmarkedObservedMax > 0:
				// When even the future group exceeds the mark cap, its
				// newest unmarked observation can belong to a survivor.
				upper = max(min(w.state.Inventory.UnmarkedObservedMax, now-1), w.batchLatest)
			}
		}
		switch {
		case upper > 0:
			if retained.Rows > 0 && !w.state.UnverifiedOrdering && w.state.OrderingUncertainThrough == 0 {
				// Ordered size and age evictions remove a prefix of the stream.
				upper = min(upper, retained.FirstJournalUsec-1)
			}
		case retained.Rows > 0:
			upper = min(retained.FirstJournalUsec-1, now-1)
		default:
			upper = w.lastEvent
		}
		usec = max(usec, upper)
	}
	if usec > 0 {
		w.state.ExpiredBefore = max(w.state.ExpiredBefore, usec+1)
	}
	w.state.InventoryIncomplete = sample.incomplete
	if expected < accounted || appended > w.synced || newTailWithoutWrites {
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
	// With verified ordering, the extremes of the head and tail files
	// describe the stream's observed edges.
	if sample.incomplete || w.state.UnverifiedOrdering || w.state.OrderingUncertainThrough != 0 {
		retained.FirstObservedUsec, retained.LastObservedUsec = 0, 0
	}
	w.retained = &retained
}

type inventorySample struct {
	retained            Retained
	marks               map[string]retentionMark
	unmarkedObservedMax int64
	incomplete          bool
}

func sampleInventory(inventory eventjournal.RetentionInventory, now int64) inventorySample {
	sample := inventorySample{
		retained:   Retained{Bytes: inventory.Bytes},
		marks:      make(map[string]retentionMark, min(maxFileMarks, len(inventory.Files))),
		incomplete: len(inventory.Files) > maxFileMarks,
	}
	mark := func(file sdkjournal.RootRetentionFile, observed int64) {
		key := fmt.Sprintf("%s:%d", file.SeqnumID, file.HeadSeqnum)
		sample.marks[key] = retentionMark{TailUsec: int64(file.TailRealtime), Rows: file.Entries, ObservedMax: observed}
	}
	// A future-dated observation can survive after later physical files
	// expire. Mark these survivors first to keep them out of the unmarked bound.
	var futureMarked int
	if sample.incomplete && len(inventory.Observed) != 0 {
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

	var head, tail sdkjournal.RootRetentionFile
	unmarkedKnown := true
	for _, file := range inventory.Files {
		if file.Entries == 0 {
			continue
		}
		sample.retained.Rows += file.Entries
		if head.Entries == 0 || file.HeadRealtime < head.HeadRealtime {
			head = file
		}
		if tail.Entries == 0 || file.TailRealtime > tail.TailRealtime {
			tail = file
		}
		observed := int64(inventory.Observed[file.Path].LatestUsec)
		switch {
		case futureMarked > 0 && observed > now:
			futureMarked--
		case len(sample.marks) < maxFileMarks:
			mark(file, observed)
		default:
			unmarkedKnown = unmarkedKnown && observed > 0
			sample.unmarkedObservedMax = max(sample.unmarkedObservedMax, observed)
		}
	}
	sample.retained.FirstJournalUsec = int64(head.HeadRealtime)
	sample.retained.LastJournalUsec = int64(tail.TailRealtime)
	first, last := inventory.Observed[head.Path].EarliestUsec, inventory.Observed[tail.Path].LatestUsec
	if first > 0 && last > 0 {
		sample.retained.FirstObservedUsec, sample.retained.LastObservedUsec = int64(first), int64(last)
	}
	if !unmarkedKnown {
		sample.unmarkedObservedMax = 0
	}
	return sample
}
