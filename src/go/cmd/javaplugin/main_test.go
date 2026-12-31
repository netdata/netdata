// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/host"

	"github.com/stretchr/testify/require"
)

func TestStatusNamesTheApplications(t *testing.T) {
	var out strings.Builder
	require.NoError(t, writeStatus(&out, nil))
	require.Equal(t, "No running Java application has the agent of Netdata.\n", out.String())

	out.Reset()
	require.NoError(t, writeStatus(&out, []host.LoadedJVM{
		{PID: 812, Application: "orders", Owner: "orders@eu.service"},
		{PID: 1204567, Application: "java"},
	}))
	require.Equal(t, ""+
		"PID      APPLICATION  OWNER\n"+
		"812      orders       orders@eu.service\n"+
		"1204567  java         unknown\n", out.String())
}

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
