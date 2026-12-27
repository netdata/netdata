// SPDX-License-Identifier: GPL-3.0-or-later

package marker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// No process has this PID, which exceeds the kernel's maximum.
const testPID = 1 << 23

func writeStat(t *testing.T, root, state, start string) {
	t.Helper()
	path := procfs.Path(root, testPID, "stat")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	stat := "1 (java) " + state + " " + strings.Repeat("0 ", 18) + start + " 0"
	require.NoError(t, os.WriteFile(path, []byte(stat), 0o600))
}

func TestMarkerLifetime(t *testing.T) {
	id := procfs.ID{PID: testPID, StartTime: 7}
	tests := map[string]struct {
		state, start string
		living       []procfs.ID
	}{
		"running":            {state: "S", start: "7", living: []procfs.ID{id}},
		"unreadable process": {state: "S", start: "x", living: []procfs.ID{id}},
		"reused PID":         {state: "S", start: "8"},
		"zombie":             {state: "Z", start: "7"},
		"exited":             {},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root, dir := t.TempDir(), t.TempDir()
			require.NoError(t, Create(dir, id))
			require.ErrorIs(t, Create(dir, id), os.ErrExist, "a process must not be marked twice")
			if test.state != "" {
				writeStat(t, root, test.state, test.start)
			}

			living, err := Living(root, dir)
			require.NoError(t, err)
			assert.Equal(t, test.living, living)
			marked, err := Exists(dir, id)
			require.NoError(t, err)
			assert.True(t, marked, "reading must not remove a marker")

			require.NoError(t, RemoveExited(root, dir))
			marked, err = Exists(dir, id)
			require.NoError(t, err)
			assert.Equal(t, len(test.living) > 0, marked)
		})
	}
}

func TestForeignFilesRemain(t *testing.T) {
	dir := t.TempDir()
	names := []string{"+42-1", "0-1", "042-1", "42", "42-", "42-0", "42-01", "42-1-1", "42-x", "x-1", "42:1"}
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0o600))
	}

	living, err := Living(t.TempDir(), dir)
	require.NoError(t, err)
	assert.Empty(t, living)
	require.NoError(t, RemoveExited(t.TempDir(), dir))
	for _, name := range names {
		assert.FileExists(t, filepath.Join(dir, name))
	}
}

func TestNoDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	living, err := Living(t.TempDir(), dir)
	require.NoError(t, err)
	assert.Empty(t, living)
	require.NoError(t, RemoveExited(t.TempDir(), dir))
}

func TestUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	id := procfs.ID{PID: testPID, StartTime: 7}
	dir := t.TempDir()
	require.NoError(t, Create(dir, id))
	require.NoError(t, os.Chmod(dir, 0))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	_, err := Living(t.TempDir(), dir)
	require.ErrorIs(t, err, os.ErrPermission)
	_, err = Exists(dir, id)
	require.ErrorIs(t, err, os.ErrPermission)
}
