// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func openHistoryWriter(ctx context.Context, dir string, policy eventjournal.Policy, host eventjournal.Host, capacity int) (streamWriter, error) {
	writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[dns.Event]{
		Dir:                 dir,
		Source:              Source,
		Policy:              policy,
		Host:                host,
		Encoder:             encoder{},
		QueueCapacity:       capacity,
		Name:                "DNS history",
		UniqueOwnerRealtime: true,
	})
	if err != nil {
		return nil, err
	}
	return writer, writer.Start()
}

func (w *worker) ensureWriter(create bool) {
	if w.writer != nil || w.store.now().Before(w.retryAt) {
		return
	}
	if w.lease == nil {
		if err := w.load(create); err != nil {
			w.failedStorage()
			return
		}
		if w.lease == nil {
			return
		}
	}

	policy := w.state.Policy
	if finitePolicy(w.policy) {
		policy = w.policy
	}
	if !finitePolicy(policy) {
		policy = defaultPolicy()
	}
	w.state.Policy = policy
	// Persist the policy before opening the stream. A process killed during
	// first open or reconfiguration still leaves a finite idle retention policy.
	if !w.persist() {
		w.failedStorage()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openBudget)
	defer cancel()
	writer, err := w.store.open(ctx, policy)
	if err != nil {
		w.failedStorage()
		return
	}
	w.writer = writer
	w.absent, w.storageFailed = false, false
	w.refresh()
	if w.writer != nil {
		w.publishProof()
	}
}

func (w *worker) load(create bool) error {
	dir := w.store.dir
	exists, err := prepareStreamDir(dir, create, safefile.SyncDir)
	if err != nil {
		return err
	}
	if !exists {
		w.absent = true
		return nil
	}
	locker := filelock.New(dir)
	locked, err := locker.Lock(ownerLockName)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("DNS history recorder already owned")
	}
	state, err := readLedger(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errInvalidLedger) {
		_ = locker.Unlock(ownerLockName)
		return err
	}
	if err := pruneLedgerTemps(dir); err != nil {
		_ = locker.Unlock(ownerLockName)
		return err
	}
	if err == nil {
		last := latestEvidence(state.Intervals)
		w.lastEvent = max(w.lastEvent, last)
		state.clockOverlap(w.start, last)
		state.clockOverlap(w.state.ClockAfter, w.state.ClockBefore)
		state.CaptureLoss.merge(w.state.CaptureLoss)
		for _, bucket := range w.state.OlderLosses {
			state.addOlderLoss(bucket)
		}
		for _, evidence := range w.state.OverlappingLosses {
			state.addOverlappingLoss(evidence)
		}
		// The ledger clips intervals against the previous owner's durable evidence
		// and preserves the original ranges of overlapping loss counters.
		for _, evidence := range w.state.Intervals {
			state.add(evidence)
		}
		w.state = state
	}
	w.state.Version = stateVersion
	w.absent = false
	w.lease = locker
	w.storageFailed = false
	return nil
}

func latestEvidence(intervals []Interval) int64 {
	if len(intervals) == 0 {
		return 0
	}
	return intervals[len(intervals)-1].BeforeUsec
}

func (w *worker) persist() bool {
	if w.lease == nil {
		return false
	}
	before := w.store.now().Add(-w.state.Policy.MaxDuration).UnixMicro()
	if w.state.Policy.MaxDuration > 0 {
		w.state.prune(before)
	}
	if err := w.state.save(w.store.dir); err != nil {
		w.storageFailed = true
		w.checkpointStorageFault = w.run != nil
		return false
	}
	w.storageFailed = w.writer == nil
	if !w.storageFailed {
		w.publishProof()
	}
	return true
}

func (w *worker) publishProof() {
	for i := len(w.state.Intervals) - 1; i >= 0; i-- {
		if w.state.Intervals[i].State == StateVerified {
			w.store.verifiedThrough.Store(w.state.Intervals[i].BeforeUsec)
			return
		}
	}
	w.store.verifiedThrough.Store(0)
}

func (w *worker) failedStorage() {
	w.storageFailed = true
	w.checkpointStorageFault = w.run != nil
	w.retryAt = w.store.now().Add(retryInterval)
	w.retained = nil
}

func (w *worker) writerFailed() {
	w.failedStorage()
	w.losses.UncertainWrites += w.pending
	w.pending = 0
	w.closeWriter()
}

func (w *worker) closeWriter() {
	if w.writer != nil {
		if err := w.writer.Close(); err != nil {
			w.failedStorage()
		}
		w.writer = nil
	}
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
