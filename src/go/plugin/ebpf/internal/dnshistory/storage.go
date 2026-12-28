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

	policy := w.policy
	if !finitePolicy(policy) {
		policy = w.stored.Policy
	}
	if !finitePolicy(policy) {
		policy = defaultPolicy()
	}
	// Persist before opening the stream so an interrupted first open or
	// reconfiguration still leaves a finite policy for idle retention.
	if w.stored.Version != policyVersion || w.stored.Policy != policy {
		if err := savePolicy(w.store.dir, policy); err != nil {
			w.failedStorage()
			return
		}
		w.stored = storedPolicy{Version: policyVersion, Policy: policy}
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
}

func (w *worker) load(create bool) error {
	dir := w.store.dir
	exists, err := prepareStreamDir(dir, create, safefile.SyncDir)
	if err != nil {
		return err
	}
	if !exists {
		w.absent, w.storageFailed = true, false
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
	stored, err := readStoredPolicy(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errInvalidPolicy) {
		_ = locker.Unlock(ownerLockName)
		return err
	}
	if err := prunePolicyTemps(dir); err != nil {
		_ = locker.Unlock(ownerLockName)
		return err
	}
	w.stored = stored
	w.absent = false
	w.lease = locker
	w.storageFailed = false
	return nil
}

func (w *worker) failedStorage() {
	w.receipt.Uncertain += w.pending
	w.pending = 0
	w.storageFailed = true
	w.store.queryFiles.Store(nil)
	w.writeFault = w.run.recording()
	w.retryAt = w.store.now().Add(retryInterval)
	w.retained = nil
	w.breakWindow(ReasonStorage, w.lastAt, max(w.lastAt, afterUsec(w.latestWrite)))
}

func (w *worker) writerFailed() {
	w.failedStorage()
	w.closeWriter()
}

func (w *worker) closeWriter() error {
	if w.writer == nil {
		return nil
	}
	err := w.writer.Close()
	if err != nil {
		w.failedStorage()
	}
	w.writer = nil
	w.retentionBaseline = false
	return err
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
