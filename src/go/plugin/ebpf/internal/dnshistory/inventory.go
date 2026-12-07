// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"errors"
	"fmt"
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

	files := make(map[string]fileMark, min(maxFileMarks, len(inventory.Files)))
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
			files[key] = fileMark{TailUsec: int64(file.TailRealtime), Rows: file.Entries}
		}
	}

	incomplete := len(inventory.Files) > maxFileMarks
	var previouslyRetained, removed uint64
	usec := int64(0)
	for id, previous := range w.state.Files {
		previouslyRetained += previous.Rows
		if current := files[id]; !incomplete && current.Rows < previous.Rows {
			removed += previous.Rows - current.Rows
			usec = max(usec, previous.TailUsec)
		}
	}
	expected := previouslyRetained + w.synced
	if !w.state.InventoryIncomplete && expected > retained.Rows+removed {
		// Several rotations may occur between checkpoints. When files appeared
		// and vanished entirely between samples, the oldest surviving physical
		// timestamp is a conservative boundary for verified history.
		if head.Entries > 0 {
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
	w.synced = 0
	w.state.Files = files
	retained.FirstJournalUsec = int64(head.HeadRealtime)
	retained.LastJournalUsec = int64(tail.TailRealtime)
	if expected < retained.Rows {
		// A crash can leave rows beyond the last durable recorder checkpoint;
		// their source ordering has not been verified by this owner.
		w.state.UnverifiedOrdering = true
	}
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

func createStreamDir(dir string) error {
	parent := filepath.Dir(dir)
	mode := safefile.Mode{Perm: 0o750}
	if err := safefile.EnsureDir(parent, mode); err != nil {
		return err
	}
	if err := safefile.SyncDir(filepath.Dir(parent)); err != nil {
		return err
	}
	if err := safefile.EnsureDir(dir, mode); err != nil {
		return err
	}
	return safefile.SyncDir(parent)
}
