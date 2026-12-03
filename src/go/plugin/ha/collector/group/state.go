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

// parseState accepts only the exact bytes takeOver writes. Anything else, even
// valid JSON such as a duplicate or case-variant key, is refused rather than
// read as some epoch, which could lower it.
func parseState(data []byte) (groupState, error) {
	var st groupState
	if err := json.Unmarshal(data, &st); err != nil {
		return groupState{}, err
	}
	if st.TakeoverEpoch == 0 {
		return groupState{}, errors.New("no takeover epoch")
	}
	want, err := encodeState(st)
	if err != nil {
		return groupState{}, err
	}
	if !bytes.Equal(data, want) {
		return groupState{}, errors.New("not a state this plugin writes")
	}
	return st, nil
}

func encodeState(st groupState) ([]byte, error) {
	data, err := json.Marshal(st)
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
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
	data, err := encodeState(st)
	if err != nil {
		return 0, err
	}
	if err := safefile.Replace(path, data, safefile.Mode{
		Perm: 0640,
	}); err != nil {
		return 0, fmt.Errorf("write group state %s: %w", path, err)
	}
	if err := safefile.SyncDir(dir); err != nil {
		return 0, fmt.Errorf("sync group state directory %s: %w", dir, err)
	}
	return st.TakeoverEpoch, nil
}

// ensureStateDir creates the state directory and syncs its parent, so that the
// directory entry, and with it the epoch written into it, survives a crash. The
// parent is synced on every takeover, not only when the directory is new: a
// failed first sync would otherwise never be repeated.
func ensureStateDir(dir string) error {
	if err := safefile.EnsureDir(dir, safefile.Mode{
		Perm: 0750,
	}); err != nil {
		return fmt.Errorf("create group state directory %s: %w", dir, err)
	}
	if err := safefile.SyncDir(filepath.Dir(dir)); err != nil {
		return fmt.Errorf("sync the parent of group state directory %s: %w", dir, err)
	}
	return nil
}
