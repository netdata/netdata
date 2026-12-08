// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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

type bytePruneEvents struct {
	archived, deleted []string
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
	if err != nil {
		return nil, err
	}
	if r := s.observedAge; r != nil {
		r.cacheRecentlyArchived(inventory.Files)
	}
	if inventory.Bytes <= s.ownerMaxSize {
		return nil, nil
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
	bounds := s.byteEvictionBounds(before.Files)
	var events bytePruneEvents
	s.bytePruneEvents = &events
	err = s.log.EnforceRetention()
	s.bytePruneEvents = nil
	s.checkRetention = false
	policy := s.log.RootRetentionPolicy()
	policy.MaxBytes = nil
	return errors.Join(err, s.log.SetRootRetentionPolicy(policy), s.recordByteEvictions(before.Files, events, bounds))
}

func (s *sdkSink) byteEvictionBounds(files []sdkjournal.RootRetentionFile) map[string]uint64 {
	r := s.observedAge
	if r == nil {
		return nil
	}
	bounds := make(map[string]uint64, len(files))
	for _, file := range files {
		if file.Entries == 0 {
			continue
		}
		if file.Active {
			if file.Path == s.log.ActivePath() && r.active.valid {
				bounds[file.Path] = r.active.LatestUsec
			}
			continue
		}
		// Byte pruning can run with unopened or unreadable archives. Only
		// attach source bounds already known to the writer.
		if observed, ok := r.cachedArchiveRange(file); ok {
			bounds[file.Path] = observed.LatestUsec
		} else if observed, ok := r.byteRanges[file.Path]; ok && observed.matches(file) {
			bounds[file.Path] = observed.LatestUsec
		}
	}
	return bounds
}

func (s *sdkSink) recordByteEvictions(before []sdkjournal.RootRetentionFile, events bytePruneEvents, bounds map[string]uint64) (err error) {
	if len(events.deleted) == 0 {
		return nil
	}
	files := make(map[string]sdkjournal.RootRetentionFile, len(before))
	active := make(map[string]sdkjournal.RootRetentionFile)
	for _, file := range before {
		files[file.Path] = file
		if file.Active {
			active[filepath.Dir(file.Path)] = file
		}
	}
	// An active file can become an archive during SDK maintenance. The
	// owner layout has one active file for this source per machine directory.
	for _, path := range events.archived {
		if file, ok := active[filepath.Dir(path)]; ok {
			files[path] = file
		}
	}
	for _, path := range events.deleted {
		file, ok := files[path]
		if !ok {
			err = errors.Join(err, fmt.Errorf("evicted journal %s was missing from the pre-retention inventory", path))
			continue
		}
		s.evictions.add(file.Entries, bounds[file.Path])
		if r := s.observedAge; r != nil {
			delete(r.archives, path)
			delete(r.byteRanges, path)
		}
	}
	return err
}

func (s *sdkSink) closeLog() error {
	if _, err := s.enableOwnerSizeIfNeeded(); err != nil {
		return errors.Join(err, s.log.CloseWithoutRetention())
	}
	return s.log.Close()
}
