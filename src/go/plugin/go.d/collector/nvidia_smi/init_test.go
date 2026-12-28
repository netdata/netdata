// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"path/filepath"
	"runtime"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_Init(t *testing.T) {
	c := New()
	c.UpdateEvery = 10
	c.LoopMode = true
	if runtime.GOOS == "windows" {
		c.BinaryPath = collecttest.InstallFakeExecutable(t, "nvidia-smi")
	} else {
		c.BinaryPath = "/bin/sh" // Init accepts only binaries owned by root; it does not run them.
	}
	require.NoError(t, c.Init(t.Context()))
	assert.Equal(t, runtime.GOOS != "windows", c.LoopMode)

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Init_NotInstalled(t *testing.T) {
	hideNvidiaSMI(t)
	c := New()
	require.ErrorContains(t, c.Init(t.Context()), "find nvidia-smi: executable not found")
	c.Cleanup(t.Context())
}

func TestFindNvidiaSMI(t *testing.T) {
	custom := collecttest.InstallFakeExecutable(t, "nvidia-smi")
	inPath := collecttest.InstallFakeExecutable(t, "nvidia-smi")
	require.NotEqual(t, custom, inPath)

	for name, tc := range map[string]struct {
		configured string
		want       string
	}{
		"configured path":                {configured: custom, want: custom},
		"no configured path":             {configured: "", want: inPath},
		"configured path does not exist": {configured: filepath.Join(t.TempDir(), "nvidia-smi"), want: inPath},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := findNvidiaSMI(tc.configured)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// hideNvidiaSMI hides an installed nvidia-smi from the binary lookup.
func hideNvidiaSMI(t *testing.T) {
	t.Helper()
	for _, name := range []string{"PATH", "ProgramFiles", "SystemRoot"} {
		t.Setenv(name, t.TempDir())
	}
}
