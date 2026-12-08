// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

type observedEdges struct {
	path     string
	physical uint64
	usec     int64
}

func (w *worker) refresh() {
	if w.writer == nil {
		return
	}
	inventory, err := w.writer.RetentionInventory()
	if err != nil {
		w.retained = nil
		w.writerFailed()
		return
	}
	w.store.observeQueryFiles(inventory.Files)
	w.synced += w.pending
	w.confirmed += w.pending
	w.pending = 0

	files := make(map[string]retentionMark, min(maxFileMarks, len(inventory.Files)))
	var head, tail sdkjournal.RootRetentionFile
	retained := &Retained{Bytes: inventory.Bytes}
	for _, file := range inventory.Files {
		if file.Entries == 0 {
			continue
		}
		retained.Rows += file.Entries
		if head.Entries == 0 || file.HeadRealtime < head.HeadRealtime {
			head = file
		}
		if tail.Entries == 0 || file.TailRealtime > tail.TailRealtime {
			tail = file
		}
		if len(files) < maxFileMarks {
			key := fmt.Sprintf("%s:%d", file.SeqnumID, file.HeadSeqnum)
			files[key] = retentionMark{
				TailUsec: int64(file.TailRealtime), Rows: file.Entries,
				ObservedMax: int64(inventory.LatestObserved[file.Path]),
			}
		}
	}
	retained.FirstJournalUsec = int64(head.HeadRealtime)
	retained.LastJournalUsec = int64(tail.TailRealtime)

	incomplete := len(inventory.Files) > maxFileMarks
	var previouslyRetained, removed, appended uint64
	usec := int64(0)
	for id, previous := range w.state.Files {
		previouslyRetained += previous.Rows
		current := files[id]
		switch {
		case current.Rows > previous.Rows:
			appended += current.Rows - previous.Rows
		case !incomplete && current.Rows < previous.Rows:
			removed += previous.Rows - current.Rows
			end := previous.ObservedMax
			if end == 0 {
				// Old ledgers have only the physical upper bound.
				end = previous.TailUsec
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
		// With complete inventories on both sides, the remaining missing rows
		// were written and evicted between samples. Bound them by the observed
		// times in that batch, including when its physical cursors run ahead.
		if !incomplete && !w.state.InventoryIncomplete && w.batchLatest > 0 {
			upper := w.batchLatest
			if head.Entries > 0 && !w.state.UnverifiedOrdering && w.state.OrderingUncertainThrough == 0 {
				// Ordered size and age evictions remove a prefix of the stream.
				upper = min(upper, int64(head.HeadRealtime)-1)
			}
			usec = max(usec, upper)
		} else if head.Entries > 0 {
			usec = max(usec, int64(head.HeadRealtime)-1)
		} else {
			usec = max(usec, w.lastEvent)
		}
	}
	if usec > 0 {
		w.state.ExpiredBefore = max(w.state.ExpiredBefore, usec+1)
	}
	w.state.InventoryIncomplete = incomplete
	if w.synced > 0 && tail.Active && w.lastWritten > 0 {
		w.observedTail = observedEdges{path: tail.Path, physical: tail.TailRealtime, usec: w.lastWritten}
	}
	if expected < accounted || appended > w.synced || newTailWithoutWrites {
		// A crash can leave rows beyond the last durable recorder checkpoint;
		// their source ordering has not been verified by this owner. An older
		// ledger without an inventory total only supplies its marked row count.
		w.state.UnverifiedOrdering = true
	}
	w.synced, w.batchLatest = 0, 0
	w.state.Files = files
	w.state.Inventory = &retentionMark{Rows: retained.Rows, TailUsec: retained.LastJournalUsec}
	if !incomplete {
		if w.state.UnverifiedOrdering {
			w.state.OrderingUncertainThrough = max(w.state.OrderingUncertainThrough, retained.LastJournalUsec)
			w.state.UnverifiedOrdering = false
		}
		if retained.Rows == 0 || retained.FirstJournalUsec > w.state.OrderingUncertainThrough {
			w.state.OrderingUncertainThrough = 0
		}
	}
	w.head, w.tail = head, tail
	w.retained = retained
}

// readObservedEdges is only on a Logs request, never on a capture or
// checkpoint. The unchanged edge uses the previous exact source time.
func (w *worker) readObservedEdges() {
	r := w.retained
	if r == nil || r.Rows == 0 || w.state.UnverifiedOrdering || w.state.OrderingUncertainThrough != 0 || w.state.InventoryIncomplete {
		return
	}
	head, errHead := observedEdge(w.head, false, w.observedHead)
	tail, errTail := observedEdge(w.tail, true, w.observedTail)
	if errHead != nil || errTail != nil {
		return
	}
	w.observedHead, w.observedTail = head, tail
	output := *r
	output.FirstObservedUsec, output.LastObservedUsec = head.usec, tail.usec
	w.retained = &output
}

func observedEdge(file sdkjournal.RootRetentionFile, tail bool, cached observedEdges) (_ observedEdges, err error) {
	realtime := file.HeadRealtime
	if tail {
		realtime = file.TailRealtime
	}
	if cached.path == file.Path && cached.physical == realtime {
		return cached, nil
	}
	reader, err := sdkjournal.OpenFile(file.Path)
	if err != nil {
		return observedEdges{}, err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	if tail {
		err = reader.SeekRealtimeUsec(realtime)
	} else {
		err = reader.SeekHead()
	}
	if err != nil {
		return observedEdges{}, err
	}
	if err := reader.Next(); err != nil {
		return observedEdges{}, err
	}
	raw, ok, err := reader.GetRaw([]byte(FieldObserved))
	if err != nil || !ok {
		return observedEdges{}, errors.New("DNS history source time unavailable")
	}
	usec, err := strconv.ParseInt(string(raw), 10, 64)
	return observedEdges{path: file.Path, physical: realtime, usec: usec}, err
}

func prepareStreamDir(dir string, create bool, syncDir func(string) error) (bool, error) {
	parent := filepath.Dir(dir)
	root := filepath.Dir(parent)
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A missing log root is a storage error, even with recording off.
		if _, err := os.Stat(root); err != nil {
			return false, err
		}
		if !create {
			return false, nil
		}
		mode := safefile.Mode{Perm: 0o750}
		if err := safefile.EnsureDir(parent, mode); err != nil {
			return false, err
		}
		if err := safefile.EnsureDir(dir, mode); err != nil {
			return false, err
		}
	case err != nil:
		return false, err
	case !info.IsDir():
		return false, errors.New("invalid DNS history stream directory")
	}
	// A previous attempt can leave both directories visible after a failed
	// namespace sync. Complete both barriers before taking the writer lease.
	if err := syncDir(root); err != nil {
		return false, err
	}
	if err := syncDir(parent); err != nil {
		return false, err
	}
	return true, nil
}
