// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	dir := filepath.Join(t.TempDir(), "java")
	j, err := openJournal(dir, testBootID)
	require.NoError(t, err)
	previous := j.state
	j.close()

	bootID := strings.Repeat("b", len(testBootID))
	next, err := openJournal(dir, bootID)
	require.NoError(t, err)
	defer next.close()
	assert.Equal(t, bootID, next.state.BootID)
	assert.NotEqual(t, previous.Receiver, next.state.Receiver)
}

func TestJournalRefusesUnsafeState(t *testing.T) {
	const stateFile = "state.json"
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, dir string)
		// Listing residual PIDs only reads the file.
		listed bool
	}{
		"directory open to the group": {
			prepare: func(t *testing.T, dir string) { require.NoError(t, os.Chmod(dir, 0750)) },
			listed:  true,
		},
		"directory open to others": {
			prepare: func(t *testing.T, dir string) { require.NoError(t, os.Chmod(dir, 0701)) },
			listed:  true,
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

			pids, err := ResidualPIDs(dir)
			assert.Equal(t, tc.listed, err == nil)
			assert.Empty(t, pids)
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
