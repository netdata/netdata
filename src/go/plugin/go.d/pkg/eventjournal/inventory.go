// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

// ObservedRange contains the earliest and latest source times in a journal file.
type ObservedRange struct {
	EarliestUsec, LatestUsec uint64
}

// RetentionInventory describes the files behind a flushed writer. Observed
// contains the source time range of each populated file with observed-time retention.
type RetentionInventory struct {
	sdkjournal.RootRetentionInventory
	Observed map[string]ObservedRange

	// UniqueOwnerRealtime streams report rows evicted by owner retention since
	// the previous successful inventory (or since open for the first inventory).
	EvictedRows uint64
	// EvictedThroughUsec is an inclusive upper bound on the evicted source
	// times. Zero means the bound is unavailable.
	EvictedThroughUsec uint64
	// ContinuityLost indicates that a previously inventoried populated file
	// lost rows or disappeared without being fully accounted for by retention.
	ContinuityLost bool
}

type retentionFileKey struct {
	machine, sequence        sdkjournal.UUID
	headSeqnum, headRealtime uint64
}

func retentionKey(file sdkjournal.RootRetentionFile) retentionFileKey {
	return retentionFileKey{file.MachineID, file.SeqnumID, file.HeadSeqnum, file.HeadRealtime}
}

func (s *sdkSink) sampleContinuity(files []sdkjournal.RootRetentionFile) bool {
	current := make(map[retentionFileKey]uint64, len(files))
	for _, file := range files {
		if file.Entries > 0 {
			current[retentionKey(file)] = file.Entries
		}
	}
	lost := false
	for key, rows := range s.inventoriedFiles {
		if current[key] < rows {
			lost = true
			break
		}
	}
	s.inventoriedFiles = current
	return lost
}

// Retained is the actual stream inventory before applying query filters.
// Journal timestamps describe physical commit order. Observed bounds are
// available when every populated file has a source time range.
type Retained struct {
	Rows              uint64 `json:"rows"`
	Bytes             uint64 `json:"bytes"`
	FirstJournalUsec  int64  `json:"first_journal_usec,omitempty"`
	LastJournalUsec   int64  `json:"last_journal_usec,omitempty"`
	FirstObservedUsec int64  `json:"first_observed_usec,omitempty"`
	LastObservedUsec  int64  `json:"last_observed_usec,omitempty"`
}

// Summary combines retained row counts and timestamp bounds across files.
func (i RetentionInventory) Summary() Retained {
	retained := Retained{Bytes: i.Bytes}
	observedKnown := true
	for _, file := range i.Files {
		if file.Entries == 0 {
			continue
		}
		if retained.Rows == 0 || int64(file.HeadRealtime) < retained.FirstJournalUsec {
			retained.FirstJournalUsec = int64(file.HeadRealtime)
		}
		retained.Rows += file.Entries
		retained.LastJournalUsec = max(retained.LastJournalUsec, int64(file.TailRealtime))
		bounds := i.Observed[file.Path]
		earliest, latest := int64(bounds.EarliestUsec), int64(bounds.LatestUsec)
		if earliest <= 0 || latest < earliest {
			observedKnown = false
			continue
		}
		if retained.FirstObservedUsec == 0 || earliest < retained.FirstObservedUsec {
			retained.FirstObservedUsec = earliest
		}
		retained.LastObservedUsec = max(retained.LastObservedUsec, latest)
	}
	if !observedKnown {
		retained.FirstObservedUsec, retained.LastObservedUsec = 0, 0
	}
	return retained
}

type retentionEvictions struct {
	rows, through uint64
}

func (s *sdkSink) recordEviction(key retentionFileKey, rows, through uint64) {
	// Keep the prior entry count if the file had already shrunk before its
	// eviction. The next inventory then reports the unexplained loss.
	if rows >= s.inventoriedFiles[key] {
		delete(s.inventoriedFiles, key)
	}
	s.evictions.add(rows, through)
}

func (e *retentionEvictions) add(rows, through uint64) {
	if rows == 0 {
		return
	}
	if e.rows == 0 {
		e.through = through
	} else if e.through > 0 {
		if through == 0 {
			e.through = 0
		} else {
			e.through = max(e.through, through)
		}
	}
	e.rows += rows
}
