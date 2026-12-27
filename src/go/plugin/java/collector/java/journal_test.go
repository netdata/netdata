// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestJournalBelowSymlinkedParent(t *testing.T) {
	// The Agent's state directory can be relocated behind a symlink.
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, "relocated"), 0755))
	require.NoError(t, os.Symlink("relocated", filepath.Join(root, "lib")))
	dir := filepath.Join(root, "lib", "java")

	j, err := openJournal(dir, testBootID)
	require.NoError(t, err)
	created := j.state
	j.close()
	require.FileExists(t, filepath.Join(root, "relocated", "java", "state.json"))

	reopened, err := openJournal(dir, testBootID)
	require.NoError(t, err)
	defer reopened.close()
	assert.Equal(t, created, reopened.state)
}

func TestJournalStartsOverAfterReboot(t *testing.T) {
	nextBootID := strings.Repeat("b", len(testBootID))
	for name, edit := range map[string]func(state map[string]any){
		"same format":     func(map[string]any) {},
		"other version":   func(state map[string]any) { state["version"] = protocol.Version + 1 },
		"unknown field":   func(state map[string]any) { state["added_later"] = true },
		"changed field":   func(state map[string]any) { state["attempts"] = []any{} },
		"other port":      func(state map[string]any) { state["port"] = protocol.ReceiverPort + 1 },
		"no receiver key": func(state map[string]any) { delete(state, "receiver") },
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "java")
			previous := saveEditedState(t, dir, edit)

			_, err := readJournal(dir, nextBootID)
			require.NoError(t, err)
			next, err := openJournal(dir, nextBootID)
			require.NoError(t, err)
			defer next.close()
			assert.Equal(t, nextBootID, next.state.BootID)
			assert.NotEqual(t, previous.Receiver, next.state.Receiver)

			saved, err := readJournal(dir, nextBootID)
			require.NoError(t, err)
			assert.Equal(t, next.state, saved)
		})
	}
}

// Running JVMs may depend on the state of this boot, so it is never replaced.
func TestJournalKeepsUnreadableStateOfThisBoot(t *testing.T) {
	for name, tc := range map[string]struct {
		edit    func(state map[string]any)
		wantErr string
	}{
		"other version": {
			edit:    func(state map[string]any) { state["version"] = protocol.Version + 1 },
			wantErr: "saved by another version",
		},
		"unknown field": {
			edit:    func(state map[string]any) { state["added_later"] = true },
			wantErr: "cannot decode",
		},
		"no boot ID": {
			edit:    func(state map[string]any) { delete(state, "boot_id") },
			wantErr: "cannot decode",
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "java")
			saveEditedState(t, dir, tc.edit)
			before, err := os.ReadFile(filepath.Join(dir, stateFileName))
			require.NoError(t, err)

			_, err = openJournal(dir, testBootID)
			require.ErrorContains(t, err, tc.wantErr)

			after, err := os.ReadFile(filepath.Join(dir, stateFileName))
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

// saveEditedState saves a new journal of testBootID, then edits the file as
// another version of the plugin could have written it.
func saveEditedState(t *testing.T, dir string, edit func(state map[string]any)) persistentState {
	t.Helper()
	j, err := openJournal(dir, testBootID)
	require.NoError(t, err)
	j.close()

	path := filepath.Join(dir, stateFileName)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var state map[string]any
	require.NoError(t, json.Unmarshal(data, &state))
	edit(state)
	data, err = json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0600))
	return j.state
}

func TestJournalRefusesUnsafeState(t *testing.T) {
	const stateFile = "state.json"
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, dir string)
		// Listing residual PIDs only reads the file, not its directory.
		readable bool
	}{
		"directory open to the group": {
			prepare:  func(t *testing.T, dir string) { require.NoError(t, os.Chmod(dir, 0750)) },
			readable: true,
		},
		"directory open to others": {
			prepare:  func(t *testing.T, dir string) { require.NoError(t, os.Chmod(dir, 0701)) },
			readable: true,
		},
		"symlinked directory": {
			prepare: func(t *testing.T, dir string) {
				require.NoError(t, os.Rename(dir, dir+".real"))
				require.NoError(t, os.Symlink(dir+".real", dir))
			},
		},
		"file open to the group": {
			prepare: func(t *testing.T, dir string) {
				require.NoError(t, os.Chmod(filepath.Join(dir, stateFile), 0640))
			},
		},
		"file open to others": {
			prepare: func(t *testing.T, dir string) {
				require.NoError(t, os.Chmod(filepath.Join(dir, stateFile), 0604))
			},
		},
		"symlinked file": {
			prepare: func(t *testing.T, dir string) {
				path := filepath.Join(dir, stateFile)
				require.NoError(t, os.Rename(path, path+".real"))
				require.NoError(t, os.Symlink(path+".real", path))
			},
		},
		"directory in place of the file": {
			prepare: func(t *testing.T, dir string) {
				path := filepath.Join(dir, stateFile)
				require.NoError(t, os.Remove(path))
				require.NoError(t, os.Mkdir(path, 0700))
			},
		},
		"oversized file": {
			prepare: func(t *testing.T, dir string) {
				require.NoError(t, os.Truncate(filepath.Join(dir, stateFile), maxStateSize+1))
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "java")
			j, err := openJournal(dir, testBootID)
			require.NoError(t, err)
			j.close()
			tc.prepare(t, dir)
			before := modes(t, dir)

			_, err = openJournal(dir, testBootID)
			require.Error(t, err)
			assert.Equal(t, before, modes(t, dir), "permissions are reported, not repaired")

			_, err = readJournal(dir, testBootID)
			assert.Equal(t, tc.readable, err == nil)
		})
	}
}

func modes(t *testing.T, dir string) map[string]os.FileMode {
	t.Helper()
	got := make(map[string]os.FileMode)
	for _, path := range []string{dir, filepath.Join(dir, "state.json")} {
		info, err := os.Lstat(path)
		require.NoError(t, err)
		got[path] = info.Mode()
	}
	return got
}
