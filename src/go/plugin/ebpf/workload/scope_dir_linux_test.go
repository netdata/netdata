// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"encoding/binary"
	"errors"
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
	discard := func(classification) {}
	if os.Getenv(child) == "1" {
		_, err := openScopeFeed(t.Context(), discard, t.Logf)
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
	closeFeed, err := openScopeFeed(t.Context(), discard, t.Logf)
	require.NoError(t, err)
	t.Cleanup(closeFeed)
	_, err = openScopeFeed(t.Context(), discard, t.Logf)
	require.ErrorIs(t, err, unix.EWOULDBLOCK)
	for _, name := range []string{"apps.sock", "cgroups.sock"} {
		c, err := net.Dial("unixpacket", filepath.Join(dir, name))
		require.NoError(t, err)
		require.NoError(t, c.Close())
	}
}

func TestScopeRunDirectoryACL(t *testing.T) {
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	for _, tt := range []struct {
		name string
		tag  uint16
		perm uint16
	}{
		{"named user can write", 2, 7},
		{"named group can write", 8, 7},
		{"named user can read", 2, 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The owning group can write in each case, so stat always
			// reports 0775. Only the named entry changes.
			acl := binary.LittleEndian.AppendUint32(nil, 2)
			entry := func(tag, perm uint16, id uint32) {
				acl = binary.LittleEndian.AppendUint16(acl, tag)
				acl = binary.LittleEndian.AppendUint16(acl, perm)
				acl = binary.LittleEndian.AppendUint32(acl, id)
			}
			const noID = ^uint32(0)
			entry(1, 7, noID)
			if tt.tag == 2 {
				entry(tt.tag, tt.perm, uint32(os.Getuid()+1))
			}
			entry(4, 7, noID)
			if tt.tag == 8 {
				entry(tt.tag, tt.perm, uint32(os.Getgid()+1))
			}
			entry(16, 7, noID)
			entry(32, 5, noID)
			err := unix.Setxattr(run, "system.posix_acl_access", acl, 0)
			if errors.Is(err, unix.EOPNOTSUPP) {
				t.Skip("test filesystem lacks POSIX ACLs")
			}
			require.NoError(t, err)
			st, err := os.Stat(run)
			require.NoError(t, err)
			require.EqualValues(t, 0o775, st.Mode().Perm())
			dir, err := openScopeDirectory()
			if dir != nil {
				defer dir.Close()
			}
			if tt.perm == 7 {
				require.ErrorContains(t, err, "ACL")
			} else {
				require.NoError(t, err)
			}
		})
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
	_, err = openScopeFeed(t.Context(), func(classification) {}, t.Logf)
	require.ErrorContains(t, err, "unexpected file")
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "keep", string(got))
}
