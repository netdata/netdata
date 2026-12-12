// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

// persistedState is the persisted state of one group on this member.
type persistedState struct {
	// TakeoverEpoch is the epoch at which this member last took the active role, zero when it never did. A new
	// takeover uses a higher one, so it never goes down across restarts and configuration changes.
	TakeoverEpoch uint64 `json:"takeover_epoch"`
	// ForcedStandby is set while an operator holds the member in forced standby. It is omitted when not set, so a
	// state without a hold keeps the format of a file that holds only the epoch.
	ForcedStandby bool `json:"forced_standby,omitempty"`
}

func statePath(dir, group string) string {
	return filepath.Join(dir, group+".json")
}

// readState returns the group's persisted state; a missing file is the zero state.
// A file that cannot be read or parsed is an error: starting from zero instead
// could lower the epoch.
func readState(path string) (persistedState, error) {
	data, err := safefile.ReadNoFollow(path, safefile.MaxSize)
	if errors.Is(err, os.ErrNotExist) {
		return persistedState{}, nil
	}
	if err != nil {
		return persistedState{}, fmt.Errorf("read group state %s: %w", path, err)
	}
	st, err := parseState(data)
	if err != nil {
		return persistedState{}, fmt.Errorf("parse group state %s: %w", path, err)
	}
	return st, nil
}

// parseState accepts only the exact bytes storeState writes. Anything else, even valid JSON such as a duplicate or
// case-variant key, is refused rather than read as some state, which could lower the epoch or drop a hold.
func parseState(data []byte) (persistedState, error) {
	var st persistedState
	if err := json.Unmarshal(data, &st); err != nil {
		return persistedState{}, err
	}
	want, err := encodeState(st)
	if err != nil {
		return persistedState{}, err
	}
	if !bytes.Equal(data, want) {
		return persistedState{}, errors.New("not a state this plugin writes")
	}
	return st, nil
}

func encodeState(st persistedState) ([]byte, error) {
	data, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// loadState returns the group's persisted state; the zero state when none was persisted.
func loadState(dir, group string) (persistedState, error) {
	return readState(statePath(dir, group))
}

// storeState makes the group's next state durable in place of the persisted one, prev. An epoch below the persisted
// one is refused rather than written. syncDir syncs a directory: safefile.SyncDir outside tests.
//
// replaced reports whether the file holds next: an error with replaced false means the file kept prev; with replaced
// true, the file holds next but the directory sync that makes it durable failed.
func storeState(dir, group string, prev, next persistedState, syncDir func(string) error) (replaced bool, err error) {
	path := statePath(dir, group)
	if next.TakeoverEpoch < prev.TakeoverEpoch {
		return false, fmt.Errorf("group state %s: takeover epoch would go down", path)
	}
	if err := ensureStateDir(dir, syncDir); err != nil {
		return false, err
	}
	data, err := encodeState(next)
	if err != nil {
		return false, err
	}
	if err := safefile.Replace(path, data, safefile.Mode{
		Perm: 0640,
	}); err != nil {
		return false, fmt.Errorf("write group state %s: %w", path, err)
	}
	if err := syncDir(dir); err != nil {
		return true, fmt.Errorf("sync group state directory %s: %w", dir, err)
	}
	return true, nil
}

// ensureStateDir creates the state directory and syncs its parent, so that the directory entry, and with it the state
// written into it, survives a crash. The parent is synced on every write, not only when the directory is new: a
// failed first sync would otherwise never be repeated.
func ensureStateDir(dir string, syncDir func(string) error) error {
	if err := safefile.EnsureDir(dir, safefile.Mode{
		Perm: 0750,
	}); err != nil {
		return fmt.Errorf("create group state directory %s: %w", dir, err)
	}
	if err := syncDir(filepath.Dir(dir)); err != nil {
		return fmt.Errorf("sync the parent of group state directory %s: %w", dir, err)
	}
	return nil
}
