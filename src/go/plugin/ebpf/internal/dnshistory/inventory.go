// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

func (w *worker) refresh() error {
	if w.writer == nil {
		return nil
	}
	inventory, err := w.writer.RetentionInventory()
	if err != nil {
		w.writerFailed()
		return err
	}
	w.store.queryFiles.Store(w.store.QueryView().WithFiles(inventory.Files))
	retained := inventory.Summary()
	w.store.confirmJournalCursor(uint64(retained.LastJournalUsec))

	// File identity catches replacements with the same row count. The count
	// also catches a file created and lost between two inventories.
	lost := inventory.ContinuityLost ||
		(w.retentionBaseline && w.retained.Rows+w.pending != retained.Rows+inventory.EvictedRows)
	if lost {
		w.receipt.Uncertain += w.pending
		w.uncertainEviction()
	} else {
		w.receipt.Synced += w.pending
	}
	if !lost && inventory.EvictedRows > 0 && w.latestWrite > 0 {
		// A later source time belongs to a previous run. It cannot establish
		// which part of this run expired.
		through := inventory.EvictedThroughUsec
		if through == 0 || through > uint64(w.latestWrite) {
			w.uncertainEviction()
		} else {
			w.trimWindow(afterUsec(int64(through)))
		}
	}
	w.retentionBaseline = true
	w.pending, w.retained = 0, &retained
	return nil
}

func (w *worker) uncertainEviction() {
	w.breakWindow(ReasonEvictionUnknown, w.lastAt, max(w.lastAt, afterUsec(w.latestWrite)))
}

func (w *worker) trimWindow(before int64) {
	if before <= w.safeAfter {
		return
	}
	// The first sweep starts at the recording's safe boundary, including any
	// gap inherited at startup. Consecutive sweeps extend the same interval.
	if w.gapReason != ReasonExpired {
		w.gapAfter = w.safeAfter
	}
	w.gapReason, w.safeAfter = ReasonExpired, before
	w.proof.after = max(w.proof.after, before)
	if w.proof.before <= w.proof.after {
		w.proof = Proof{}
	}
	w.publishProof()
}
