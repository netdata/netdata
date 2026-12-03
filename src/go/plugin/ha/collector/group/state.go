// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

// groupState is the persisted state of one group on this member.
type groupState struct {
	// TakeoverEpoch is the highest epoch this member has used to take the active
	// role. A new takeover uses a higher one, so it never goes down across
	// restarts and configuration changes. A stored state always holds one above zero.
	TakeoverEpoch uint64 `json:"takeover_epoch"`
}

func statePath(dir, group string) string {
	return filepath.Join(dir, group+".json")
}

// readState returns the group's persisted state; a missing file is the zero state.
// A file that cannot be read or parsed is an error: starting from zero instead
// could lower the epoch.
func readState(path string) (groupState, error) {
	data, err := safefile.ReadNoFollow(path, safefile.MaxSize)
	if errors.Is(err, os.ErrNotExist) {
		return groupState{}, nil
	}
	if err != nil {
		return groupState{}, fmt.Errorf("read group state %s: %w", path, err)
	}
	st, err := parseState(data)
	if err != nil {
		return groupState{}, fmt.Errorf("parse group state %s: %w", path, err)
	}
	return st, nil
}

// parseState accepts only what takeOver writes. Anything else, even valid JSON,
// is refused rather than read as zero, which could lower the epoch.
func parseState(data []byte) (groupState, error) {
	var st struct {
		TakeoverEpoch *uint64 `json:"takeover_epoch"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&st); err != nil {
		return groupState{}, err
	}
	if dec.More() {
		return groupState{}, errors.New("unexpected data after the state")
	}
	if st.TakeoverEpoch == nil || *st.TakeoverEpoch == 0 {
		return groupState{}, errors.New("no takeover epoch")
	}
	return groupState{TakeoverEpoch: *st.TakeoverEpoch}, nil
}

// takeOver raises the group's takeover epoch to one more than the highest one
// persisted and makes it durable before returning it.
func takeOver(dir, group string) (uint64, error) {
	if err := ensureStateDir(dir); err != nil {
		return 0, err
	}
	path := statePath(dir, group)
	st, err := readState(path)
	if err != nil {
		return 0, err
	}
	if st.TakeoverEpoch == math.MaxUint64 {
		return 0, fmt.Errorf("group state %s: takeover epoch is exhausted", path)
	}
	st.TakeoverEpoch++
	data, err := json.Marshal(st)
	if err != nil {
		return 0, err
	}
	if err := safefile.Replace(path, append(data, '\n'), safefile.Mode{
		Perm: 0640,
	}); err != nil {
		return 0, fmt.Errorf("write group state %s: %w", path, err)
	}
	if err := safefile.SyncDir(dir); err != nil {
		return 0, fmt.Errorf("sync group state directory %s: %w", dir, err)
	}
	return st.TakeoverEpoch, nil
}

// ensureStateDir creates the state directory, syncing its parent when it is new,
// so that the first epoch written into it survives a crash too.
func ensureStateDir(dir string) error {
	_, err := os.Lstat(dir)
	created := errors.Is(err, os.ErrNotExist)
	if err := safefile.EnsureDir(dir, safefile.Mode{
		Perm: 0750,
	}); err != nil {
		return fmt.Errorf("create group state directory %s: %w", dir, err)
	}
	if !created {
		return nil
	}
	if err := safefile.SyncDir(filepath.Dir(dir)); err != nil {
		return fmt.Errorf("sync the parent of group state directory %s: %w", dir, err)
	}
	return nil
}
