// SPDX-License-Identifier: GPL-3.0-or-later

package collecttest

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// InstallFakeExecutable creates an empty file that exec.LookPath(name) resolves, and returns its path. The file is
// the only executable the test can find in PATH: PATH is set to its new temporary directory for the rest of the test.
// The file cannot run; it lets a collector's Init resolve its CLI tool without the real binary.
func InstallFakeExecutable(t testing.TB, name string) string {
	t.Helper()

	// LookPath resolves PATHEXT extensions on Windows and needs the execute bit elsewhere.
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatalf("collecttest: create fake executable: %v", err)
	}
	t.Setenv("PATH", dir)

	return path
}
