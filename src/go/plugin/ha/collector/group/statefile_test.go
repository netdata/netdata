// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Every state the plugin writes reads back as itself; a state without a hold keeps the format of a file that holds
// only the epoch.
func TestStateRoundTrip(t *testing.T) {
	tests := map[string]struct {
		state persistedState
		file  string
	}{
		"epoch only": {
			state: persistedState{
				TakeoverEpoch: 5,
			},
			file: "{\"takeover_epoch\":5}\n",
		},
		"held": {
			state: persistedState{
				TakeoverEpoch: 5,
				ForcedStandby: true,
			},
			file: "{\"takeover_epoch\":5,\"forced_standby\":true}\n",
		},
		"held before any takeover": {
			state: persistedState{
				ForcedStandby: true,
			},
			file: "{\"takeover_epoch\":0,\"forced_standby\":true}\n",
		},
		"resumed before any takeover": {
			state: persistedState{},
			file:  "{\"takeover_epoch\":0}\n",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			data, err := encodeState(tc.state)
			require.NoError(t, err)
			assert.Equal(t, tc.file, string(data))
			st, err := parseState([]byte(tc.file))
			require.NoError(t, err)
			assert.Equal(t, tc.state, st)
		})
	}
}

func TestStoreState(t *testing.T) {
	errSync := errors.New("sync failed")
	tests := map[string]struct {
		prev, next persistedState
		// failSync names the directory whose sync fails: "dir" or "parent".
		failSync     string
		dirIsFile    bool
		wantReplaced bool
		wantErr      bool
		wantFile     string
	}{
		"a hold keeps the epoch": {
			prev: persistedState{
				TakeoverEpoch: 5,
			},
			next: persistedState{
				TakeoverEpoch: 5,
				ForcedStandby: true,
			},
			wantReplaced: true,
			wantFile:     "{\"takeover_epoch\":5,\"forced_standby\":true}\n",
		},
		"a takeover ends the hold in one write": {
			prev: persistedState{
				TakeoverEpoch: 5,
				ForcedStandby: true,
			},
			next: persistedState{
				TakeoverEpoch: 6,
			},
			wantReplaced: true,
			wantFile:     "{\"takeover_epoch\":6}\n",
		},
		"an epoch that goes down is refused": {
			prev: persistedState{
				TakeoverEpoch: 5,
			},
			next: persistedState{
				TakeoverEpoch: 4,
			},
			wantErr:  true,
			wantFile: "{\"takeover_epoch\":5}\n",
		},
		"a state directory that is a regular file changes nothing": {
			prev: persistedState{
				TakeoverEpoch: 5,
			},
			next: persistedState{
				TakeoverEpoch: 5,
				ForcedStandby: true,
			},
			dirIsFile: true,
			wantErr:   true,
		},
		"a failed sync of the parent changes nothing": {
			prev: persistedState{
				TakeoverEpoch: 5,
			},
			next: persistedState{
				TakeoverEpoch: 5,
				ForcedStandby: true,
			},
			failSync: "parent",
			wantErr:  true,
			wantFile: "{\"takeover_epoch\":5}\n",
		},
		"a failed sync after the replace leaves the new state": {
			prev: persistedState{
				TakeoverEpoch: 5,
			},
			next: persistedState{
				TakeoverEpoch: 5,
				ForcedStandby: true,
			},
			failSync:     "dir",
			wantReplaced: true,
			wantErr:      true,
			wantFile:     "{\"takeover_epoch\":5,\"forced_standby\":true}\n",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "ha")
			if tc.dirIsFile {
				require.NoError(t, os.WriteFile(dir, nil, 0o640))
			} else {
				_, err := storeState(dir, "pollers", persistedState{}, tc.prev, func(string) error { return nil })
				require.NoError(t, err)
			}
			syncDir := func(d string) error {
				if (tc.failSync == "dir" && d == dir) || (tc.failSync == "parent" && d == filepath.Dir(dir)) {
					return errSync
				}
				return nil
			}

			replaced, err := storeState(dir, "pollers", tc.prev, tc.next, syncDir)
			assert.Equal(t, tc.wantReplaced, replaced)
			assert.Equal(t, tc.wantErr, err != nil, "error: %v", err)
			if tc.dirIsFile {
				return
			}
			data, err := os.ReadFile(statePath(dir, "pollers"))
			require.NoError(t, err)
			assert.Equal(t, tc.wantFile, string(data))
		})
	}
}
