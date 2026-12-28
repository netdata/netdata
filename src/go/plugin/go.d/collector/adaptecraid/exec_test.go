// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeArcconfEnv makes the test binary act as ndsudo or arcconf (see runFakeArcconf) instead of running the tests.
const fakeArcconfEnv = "NETDATA_ADAPTECRAID_TEST_FAKE"

func TestMain(m *testing.M) {
	if behavior, ok := os.LookupEnv(fakeArcconfEnv); ok {
		os.Exit(runFakeArcconf(behavior, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeArcconf answers the ndsudo commands and the direct arcconf arguments that the collector sends, and fails on
// any other arguments. Behaviors:
//   - "ok": print the name of the requested report.
//   - "arcconf-missing": answer as ndsudo does when arcconf is not in its search path.
//   - "no-controller": answer as arcconf does when there is no controller with the requested number.
func runFakeArcconf(behavior string, args []string) int {
	switch behavior {
	case "arcconf-missing":
		_, _ = fmt.Fprintln(os.Stderr, "arcconf : not available in PATH.")
		return 4
	case "no-controller":
		return 6
	}
	switch argv := strings.Join(args, " "); argv {
	case "arcconf-ld-info", "GETCONFIG 1 LD":
		fmt.Print("logical")
		return 0
	case "arcconf-pd-info", "GETCONFIG 1 PD":
		fmt.Print("physical")
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %s\n", argv)
		return 125
	}
}

func TestArcconfCLI(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeArcconfEnv, "ok")

	for name, cli := range map[string]arcconfCLI{
		"ndsudo": &ndsudoArcconfCLI{
			timeout: 10 * time.Second,
		},
		"direct": &directArcconfCLI{
			arcconfPath: os.Args[0],
			timeout:     10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := cli.logicalDevices()
			require.NoError(t, err)
			assert.Equal(t, "logical", string(report))

			report, err = cli.physicalDevices()
			require.NoError(t, err)
			assert.Equal(t, "physical", string(report))
		})
	}
}

// The known errors on the integration page quote these messages.
func TestCollector_CheckErrorMessages(t *testing.T) {
	fake := os.Args[0]
	t.Cleanup(ndexec.SetRunnerPathsForTests("", fake))

	ndsudo := &ndsudoArcconfCLI{
		timeout: 10 * time.Second,
	}
	direct := &directArcconfCLI{
		arcconfPath: fake,
		timeout:     10 * time.Second,
	}

	for name, tc := range map[string]struct {
		cli      arcconfCLI
		behavior string
		wantErr  string
	}{
		"ndsudo: arcconf missing": {
			cli:      ndsudo,
			behavior: "arcconf-missing",
			wantErr: "read logical devices: RunNDSudo: " + fake +
				" arcconf-ld-info: exit status 4 (stderr: arcconf : not available in PATH.)",
		},
		"ndsudo: no controller": {
			cli:      ndsudo,
			behavior: "no-controller",
			wantErr:  "read logical devices: RunNDSudo: " + fake + " arcconf-ld-info: exit status 6 (stderr: )",
		},
		"direct: no controller": {
			cli:      direct,
			behavior: "no-controller",
			wantErr: "read logical devices: '" + fake + " GETCONFIG 1 LD' execution failed: RunDirect: " + fake +
				" GETCONFIG 1 LD: exit status 6 (stderr: )",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(fakeArcconfEnv, tc.behavior)

			assert.EqualError(t, newTestCollector(tc.cli).Check(t.Context()), tc.wantErr)
		})
	}
}
