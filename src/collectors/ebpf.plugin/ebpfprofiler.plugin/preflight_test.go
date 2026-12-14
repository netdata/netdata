// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPreflight(t *testing.T) {
	const (
		// Root on a host: every capability.
		allCaps = "000001ffffffffff"
		// The default set of a Docker container: no SYS_ADMIN, BPF, PERFMON or SYSLOG.
		dockerDefaultCaps = "00000000a80425fb"
		// The Docker default plus SYS_ADMIN.
		dockerSysAdminCaps = "00000000a82425fb"
		// BPF and PERFMON without SYS_ADMIN.
		bpfPerfmonCaps = "000000c000000000"

		visible = "0000000000000000 A fixed_percpu_data\nffffffff81000000 T startup_64\n"
		hidden  = "0000000000000000 A fixed_percpu_data\n0000000000000000 T startup_64\n"
	)
	kthreadd := map[string]string{"2/comm": "kthreadd\n", "2/cmdline": ""}
	// What a process of a container with its own PID namespace sees.
	containerShell := map[string]string{"2/comm": "sh\n", "2/cmdline": "sh\x00-c\x00true\x00"}

	tests := map[string]struct {
		euid     int
		caps     string
		kallsyms string
		pid2     map[string]string // nil means there is no process 2
		wantErr  string            // "" means the host can be profiled
	}{
		"root on the host":                  {0, allCaps, visible, kthreadd, ""},
		"BPF and PERFMON without SYS_ADMIN": {0, bpfPerfmonCaps, visible, kthreadd, ""},
		"not root":                          {201, allCaps, visible, kthreadd, "not running as root"},
		"container PID namespace":           {0, allCaps, visible, containerShell, "PID namespace"},
		"no process 2":                      {0, allCaps, visible, nil, "PID namespace"},
		"default container capabilities":    {0, dockerDefaultCaps, visible, kthreadd, "CAP_SYS_ADMIN"},
		"addresses hidden":                  {0, dockerSysAdminCaps, hidden, kthreadd, "CAP_SYSLOG"},
		"empty kallsyms":                    {0, allCaps, "", kthreadd, "CAP_SYSLOG"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			proc := t.TempDir()
			files := map[string]string{
				"self/status": "Name:\tebpf-profiler\nCapPrm:\t" + tc.caps + "\nCapEff:\t" + tc.caps + "\nCapBnd:\t" + allCaps + "\n",
				"kallsyms":    tc.kallsyms,
			}
			for path, content := range tc.pid2 {
				files[path] = content
			}
			for path, content := range files {
				full := filepath.Join(proc, path)
				require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
				require.NoError(t, os.WriteFile(full, []byte(content), 0o600))
			}

			err := preflight(proc, tc.euid)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestPreflightUnreadableProc(t *testing.T) {
	proc := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "2"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(proc, "2", "comm"), []byte("kthreadd\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(proc, "2", "cmdline"), nil, 0o600))

	tests := map[string]struct {
		status  string // "" means no file
		wantErr string
	}{
		"no status file":    {"", "status"},
		"no CapEff line":    {"Name:\tx\n", "no CapEff line"},
		"CapEff is not hex": {"CapEff:\tzz\n", "CapEff"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(proc, "self", "status")
			require.NoError(t, os.RemoveAll(filepath.Dir(path)))
			if tc.status != "" {
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(tc.status), 0o600))
			}
			assert.ErrorContains(t, preflight(proc, 0), tc.wantErr)
		})
	}
}

func TestKernelAddressesHiddenReadsABoundedPrefix(t *testing.T) {
	// More zero-address lines than the function reads, then a real address.
	proc := t.TempDir()
	content := strings.Repeat("0000000000000000 A zero\n", 5000) + "ffffffff81000000 T startup_64\n"
	require.NoError(t, os.WriteFile(filepath.Join(proc, "kallsyms"), []byte(content), 0o600))

	hidden, err := kernelAddressesHidden(proc)
	require.NoError(t, err)
	assert.True(t, hidden)
}
