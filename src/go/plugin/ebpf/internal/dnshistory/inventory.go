// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import "math"

func (w *worker) refresh() {
	if w.writer == nil {
		return
	}
	inventory, err := w.writer.RetentionInventory()
	if err != nil {
		w.writerFailed()
		return
	}
	w.store.queryFiles.Store(w.store.QueryView().WithFiles(inventory.Files))
	retained := inventory.Summary()
	w.store.confirmJournalCursor(uint64(retained.LastJournalUsec))

	// Check identity as well as row counts: replacing a populated archive
	// with a different one can leave the total unchanged.
	if inventory.ContinuityLost || (w.retentionBaseline && w.retained.Rows+w.wrote != retained.Rows+inventory.EvictedRows) {
		w.uncertainEviction()
	} else if inventory.EvictedRows > 0 && w.latestWrite > 0 {
		if inventory.EvictedThroughUsec == 0 || inventory.EvictedThroughUsec > math.MaxInt64 {
			w.uncertainEviction()
		} else {
			// An older session can leave rows dated after this session's writes.
			// Only observations recorded by this generation can limit its proof.
			through := min(int64(inventory.EvictedThroughUsec), w.latestWrite)
			w.trimWindow(afterUsec(through))
		}
	}
	w.retentionBaseline = true
	w.wrote, w.retained = 0, &retained
}

func (w *worker) uncertainEviction() {
	w.breakWindow(ReasonEvictionUnknown, w.lastAt, max(w.lastAt, afterUsec(w.latestWrite)))
}

func (w *worker) trimWindow(before int64) {
	w.expiredBefore = max(w.expiredBefore, before)
	if before <= w.safeAfter {
		return
	}
	w.safeAfter = before
	w.gapReason, w.gapAfter = ReasonExpired, 0
	w.proof.after = max(w.proof.after, before)
	if w.proof.before <= w.proof.after {
		w.proof = Proof{}
	}
	w.publishProof()
}
