// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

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
		"--help":    {"--status", "--version", "java/java.conf"},
		"-h":        {"--status", "--version", "java/java.conf"},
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

func TestStatusOutsideAgent(t *testing.T) {
	// Re-exec with no Agent environment so pluginconfig initializes from
	// the installed defaults, just as it does for the documented command.
	if base := os.Getenv("JAVA_TEST_VARLIB"); base != "" {
		buildinfo.VarLibDir = base
		os.Args = []string{"java.plugin", "--status"}
		main()
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("requires procfs")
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
