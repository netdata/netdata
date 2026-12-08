// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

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
func (s *sdkSink) enableOwnerSizeIfNeeded() (bool, error) {
	if s.ownerMaxSize == 0 {
		return false, nil
	}
	inventory, err := s.log.InspectRootRetention()
	if err != nil || inventory.Bytes <= s.ownerMaxSize {
		return false, err
	}
	if err := s.ownerCursor.checkpoint(); err != nil {
		return false, err
	}
	return true, s.log.SetRootRetentionPolicy(s.log.RootRetentionPolicy().WithMaxBytes(s.ownerMaxSize))
}

func (s *sdkSink) enforceOwnerSize() error {
	enabled, err := s.enableOwnerSizeIfNeeded()
	if !enabled || err != nil {
		return err
	}
	err = s.log.EnforceRetention()
	s.checkRetention = false
	policy := s.log.RootRetentionPolicy()
	policy.MaxBytes = nil
	return errors.Join(err, s.log.SetRootRetentionPolicy(policy))
}

func (s *sdkSink) closeLog() error {
	if _, err := s.enableOwnerSizeIfNeeded(); err != nil {
		return errors.Join(err, s.log.CloseWithoutRetention())
	}
	return s.log.Close()
}
