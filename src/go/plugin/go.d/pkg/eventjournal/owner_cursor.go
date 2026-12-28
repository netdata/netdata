// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

const (
	cursorStateName = "eventjournal-cursor"
	// The journal SDK accepts saved realtime timestamps in (0, 2^55).
	maxJournalRealtime = 1<<55 - 1
)

// ownerCursorState is accessed with the stream lease held. Persist the exact
// cursor before retention can remove the file backing it.
type ownerCursorState struct {
	path    string
	latest  uint64
	durable uint64
}

func restoreOwnerCursor(dir string, backingTail uint64) (*ownerCursorState, error) {
	state := &ownerCursorState{path: filepath.Join(dir, cursorStateName), latest: backingTail}
	raw, err := safefile.ReadNoFollow(state.path, 20)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read journal cursor checkpoint: %w", err)
	}

	saved, err := strconv.ParseUint(strings.TrimSuffix(string(raw), "\n"), 10, 64)
	if err != nil || saved == 0 || saved > maxJournalRealtime {
		return nil, fmt.Errorf("invalid journal cursor checkpoint %s", state.path)
	}
	// A prior rename may have succeeded even if its parent sync failed.
	if err := safefile.SyncDir(dir); err != nil {
		return nil, fmt.Errorf("sync journal cursor checkpoint directory %s: %w", dir, err)
	}
	state.latest = max(state.latest, saved)
	state.durable = saved
	return state, nil
}

// recoverOwnerCursor continues after the newest entry that readers can have seen, also if it is in a damaged file.
func (s *sdkSink) recoverOwnerCursor(dir string, files []sdkjournal.RootRetentionFile, damage *journalDamage) error {
	var tail uint64
	for _, file := range files {
		if damage != nil && file.Path == damage.path && file.TailRealtime > maxJournalRealtime {
			continue // part of the damage
		}
		if file.Entries > 0 {
			tail = max(tail, file.TailRealtime)
		}
	}
	if tail > maxJournalRealtime {
		return fmt.Errorf("invalid recovered journal cursor %d in %s", tail, dir)
	}
	cursor, err := restoreOwnerCursor(dir, tail)
	if err != nil {
		return err
	}
	// A process can leave readable entries whose last sync is unknown.
	// Protect their cursor before the first inventory can expose it.
	if err := cursor.checkpoint(); err != nil {
		return err
	}
	s.ownerCursor = cursor
	return nil
}

func (s *ownerCursorState) checkpoint() error {
	if s.latest <= s.durable {
		return nil
	}
	payload := strconv.AppendUint(nil, s.latest, 10)
	payload = append(payload, '\n')
	if err := safefile.Replace(s.path, payload, safefile.Mode{Perm: 0o600}); err != nil {
		return fmt.Errorf("write journal cursor checkpoint: %w", err)
	}
	if err := safefile.SyncDir(filepath.Dir(s.path)); err != nil {
		return fmt.Errorf("sync journal cursor checkpoint directory: %w", err)
	}
	s.durable = s.latest
	return nil
}

// Size remains an SDK policy. Enable it only around a maintenance call so
// implicit retention inside SDK open/append cannot unlink a cursor file
// before the checkpoint succeeds.
func (s *sdkSink) enableOwnerSizeIfNeeded() (*sdkjournal.RootRetentionInventory, error) {
	if s.ownerMaxSize == 0 {
		return nil, nil
	}
	inventory, err := s.log.InspectRootRetention()
	if err != nil || inventory.Bytes <= s.ownerMaxSize {
		return nil, err
	}
	if err := s.ownerCursor.checkpoint(); err != nil {
		return nil, err
	}
	if err := s.log.SetRootRetentionPolicy(s.log.RootRetentionPolicy().WithMaxBytes(s.ownerMaxSize)); err != nil {
		return nil, err
	}
	return &inventory, nil
}

func (s *sdkSink) enforceOwnerSize() error {
	before, err := s.enableOwnerSizeIfNeeded()
	if before == nil || err != nil {
		return err
	}
	var result sdkjournal.RootRetentionResult
	setAside, err := s.inUse.enforce(func() (err error) {
		result, err = s.log.MaintainRootRetention(time.Now())
		return err
	})
	s.checkRetention = false
	if setAside+result.DeletedFiles > 0 && result.InventoryValid {
		s.recordByteEvictions(before.Files, result.Inventory.Files)
	}
	policy := s.log.RootRetentionPolicy()
	policy.MaxBytes = nil
	return errors.Join(err, s.log.SetRootRetentionPolicy(policy))
}

func (s *sdkSink) recordByteEvictions(before, after []sdkjournal.RootRetentionFile) {
	// The SDK can archive an active file during maintenance. Its machine
	// and archive naming fields survive that rename.
	remaining := make(map[retentionFileKey]struct{}, len(after))
	for _, file := range after {
		if file.Entries > 0 {
			remaining[retentionKey(file)] = struct{}{}
		}
	}
	for _, file := range before {
		if file.Entries == 0 {
			continue
		}
		if _, present := remaining[retentionKey(file)]; present {
			continue
		}
		var through uint64
		if r := s.observedAge; r != nil {
			if bounds, known := r.cachedArchiveRange(file); known {
				through = bounds.LatestUsec
				delete(r.archives, file.Path)
			}
		}
		s.recordEviction(retentionKey(file), file.Entries, through)
	}
}

func (s *sdkSink) closeLog() error {
	if _, err := s.enableOwnerSizeIfNeeded(); err != nil {
		return errors.Join(err, s.log.CloseWithoutRetention())
	}
	return s.log.Close()
}
