// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"

	"github.com/stretchr/testify/require"
)

func TestInformationalOptions(t *testing.T) {
	if option := os.Getenv("JAVA_TEST_OPTION"); option != "" {
		buildinfo.Version = "v1.2.3"
		os.Args = []string{"java.plugin", option}
		main()
		return
	}

	for option, want := range map[string][]string{
		"--help":    {"--status", "--version", "java-activation.conf"},
		"-h":        {"--status", "--version", "java-activation.conf"},
		"--version": {"java.plugin, version: v1.2.3"},
		"-v":        {"java.plugin, version: v1.2.3"},
	} {
		t.Run(option, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestInformationalOptions$")
			cmd.Env = []string{"JAVA_TEST_OPTION=" + option}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			for _, text := range want {
				require.Contains(t, string(out), text)
			}
			require.NotContains(t, string(out), "DISABLE")
		})
	}
}

func TestIntervalTick(t *testing.T) {
	at := func(ms int64) time.Time { return time.UnixMilli(ms) }
	// Delivery of the first tick slips across the second boundary.
	// A second tick arrives in the same wall second, then one is missed.
	due := at(5980)
	for _, step := range []struct{ wake, slot, next int64 }{
		{6020, 5000, 6980},
		{6980, 6000, 7980},
		{8990, 8000, 9980},
		{9979, 0, 9980},
		{9980, 9000, 10980},
		{6120, 0, 7120},
		{7120, 7000, 8120},
	} {
		tick, next := intervalTick(due, at(step.wake))
		if step.slot == 0 {
			require.True(t, tick.IsZero())
		} else {
			require.Equal(t, at(step.slot), tick)
		}
		require.Equal(t, at(step.next), next)
		due = next
	}
}

func TestStatusOutsideAgent(t *testing.T) {
	// Re-exec with no Agent environment so pluginconfig initializes from
	// the installed defaults, just as it does for the documented command.
	if base := os.Getenv("JAVA_TEST_VARLIB"); base != "" {
		buildinfo.VarLibDir = base
		os.Args = []string{"java.plugin", "--status"}
		main()
		return
	}
	dir := t.TempDir()
	state := filepath.Join(dir, "java")
	require.NoError(t, os.Mkdir(state, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(state, "state.json"), []byte("{"), 0600))
	t.Setenv("NETDATA_LIB_DIR", "")
	t.Setenv("JAVA_TEST_VARLIB", dir)
	cmd := exec.Command(os.Args[0], "-test.run=^TestStatusOutsideAgent$")
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "unexpected status: %s", out)
	require.Contains(t, string(out), "cannot decode Java attachment state")
}
