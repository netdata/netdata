// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestScopeSocketRestarts(t *testing.T) {
	const child = "NETDATA_TEST_PROCESS_SCOPE_EXIT"
	if os.Getenv(child) == "1" {
		_, err := openScopeFeed(t.Context(), t.Logf)
		require.NoError(t, err)
		os.Exit(0) // leave the live socket files behind
	}
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	cmd := exec.Command(os.Args[0], "-test.run=^TestScopeSocketRestarts$")
	cmd.Env = append(os.Environ(), child+"=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	dir := filepath.Join(run, "ebpf-process")
	for _, name := range []string{"apps.sock", "cgroups.sock"} {
		st, err := os.Lstat(filepath.Join(dir, name))
		require.NoError(t, err)
		require.NotZero(t, st.Mode()&os.ModeSocket)
	}
	feed, err := openScopeFeed(t.Context(), t.Logf)
	require.NoError(t, err)
	t.Cleanup(feed.close)
	_, err = openScopeFeed(t.Context(), t.Logf)
	require.ErrorIs(t, err, unix.EWOULDBLOCK)
	for _, name := range []string{"apps.sock", "cgroups.sock"} {
		c, err := net.Dial("unixpacket", filepath.Join(dir, name))
		require.NoError(t, err)
		require.NoError(t, c.Close())
	}
}

func TestScopeSocketPermissions(t *testing.T) {
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	require.NoError(t, os.Chmod(run, 0o777))
	_, err := openScopeDirectory()
	require.ErrorContains(t, err, "unsafe owner or permissions")
	require.NoError(t, os.Chmod(run, 0o775)) // stock systemd unit
	dir := filepath.Join(run, "ebpf-process")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.Chmod(dir, 0o755))
	_, err = openScopeDirectory()
	require.ErrorContains(t, err, "mode 0700")
	require.NoError(t, os.Chmod(dir, 0o700))
	if os.Getuid() == 0 {
		require.NoError(t, os.Chown(dir, 65534, -1))
		_, err = openScopeDirectory()
		require.ErrorContains(t, err, "owned by uid")
		require.NoError(t, os.Chown(dir, 0, -1))
	}
	target := filepath.Join(run, "untouched")
	require.NoError(t, os.WriteFile(target, []byte("keep"), 0o600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, "apps.sock")))
	_, err = openScopeFeed(t.Context(), t.Logf)
	require.ErrorContains(t, err, "unexpected file")
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "keep", string(got))
}
