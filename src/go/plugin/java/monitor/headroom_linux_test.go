// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHeadroom(t *testing.T) {
	proc, cgroups := t.TempDir(), t.TempDir()
	write := func(root, path, data string) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(data), 0600))
	}
	write(proc, "42/cgroup", "0::/slice/app\n")
	write(proc, "meminfo", "MemAvailable: 98304 kB\n")
	write(cgroups, "slice/app/memory.max", "max\n")
	require.False(t, hasHeadroom(proc, cgroups, 42))
	write(cgroups, "slice/memory.max", "100663297\n")
	write(cgroups, "slice/memory.current", "1\n")
	require.True(t, hasHeadroom(proc, cgroups, 42))
	write(cgroups, "slice/memory.current", "2\n")
	require.False(t, hasHeadroom(proc, cgroups, 42))
	write(cgroups, "slice/memory.max", "max\n")
	require.True(t, hasHeadroom(proc, cgroups, 42))
	write(proc, "meminfo", "MemAvailable: 98303 kB\n")
	require.False(t, hasHeadroom(proc, cgroups, 42))
}
