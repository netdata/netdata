// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeStorCLIEnv makes the test binary act as ndsudo or StorCLI (see runFakeStorCLI) instead of running the tests.
const fakeStorCLIEnv = "NETDATA_STORCLI_TEST_FAKE"

func TestMain(m *testing.M) {
	if behavior, ok := os.LookupEnv(fakeStorCLIEnv); ok {
		os.Exit(runFakeStorCLI(behavior, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeStorCLI answers the ndsudo commands and the direct StorCLI arguments the runners send, and fails on any
// other arguments. Behaviors:
//   - "ok": print the name of the report.
//   - "not-found": answer as ndsudo does when StorCLI is not in its search path.
//   - "hang": do not answer.
func runFakeStorCLI(behavior string, args []string) int {
	switch behavior {
	case "not-found":
		_, _ = fmt.Fprintln(os.Stderr, "storcli : not available in PATH.")
		return 4
	case "hang":
		time.Sleep(30 * time.Second)
		return 0
	case "partial-failure":
		if len(args) > 0 && strings.Contains(args[0], "drives") {
			fmt.Printf("%s", output(failedReply(0, "No Enclosure found."), drivesReply(1, "drive1")))
		} else {
			fmt.Printf("%s", output(sasReply(0), megaRAIDReply(1), failedReply(2, "None")))
		}
		return 255
	}
	switch argv := strings.Join(args, " "); argv {
	case "storcli-controllers-info", "/cALL show all J nolog":
		fmt.Print("controllers report")
		return 0
	case "storcli-drives-info", "/cALL/eALL/sALL show all J nolog":
		fmt.Print("drives report")
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %s\n", argv)
		return 125
	}
}

func TestStorCLI(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeStorCLIEnv, "ok")

	for name, cli := range map[string]storCLI{
		"ndsudo": &ndsudoStorCLI{
			timeout: 10 * time.Second,
		},
		"direct": &directStorCLI{
			binaryPath: os.Args[0],
			timeout:    10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := cli.showControllers()
			require.NoError(t, err)
			assert.Equal(t, "controllers report", string(report))

			report, err = cli.showDrives()
			require.NoError(t, err)
			assert.Equal(t, "drives report", string(report))
		})
	}
}

// The known errors on the integration page quote these messages.
// StorCLI can exit with an error if one controller has nothing to report. The output is still complete.
func TestCollector_StorCLIPartialFailure(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeStorCLIEnv, "partial-failure")

	c := newTestCollector(&ndsudoStorCLI{
		timeout: 10 * time.Second,
	})
	require.NoError(t, collectCycle(t.Context(), t, c))
	devices := deviceReadings(c)
	assert.Equal(t, healthyHBAReadings, devices["controller 0"])
	assert.Equal(t, 1.0, devices["controller 1"]["controller_health_healthy"])
	assert.Equal(t, driveReadings, devices["controller 1 slot 0"])
	assert.Equal(t, 1.0, devices["controller 2"]["controller_health_unhealthy"])
}

func TestCollector_CheckErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("StorCLI runs through ndsudo only on Linux and BSD")
	}
	ndsudo := os.Args[0]
	t.Cleanup(ndexec.SetRunnerPathsForTests("", ndsudo))

	for name, tc := range map[string]struct {
		behavior string
		timeout  time.Duration
		wantErr  string
	}{
		"StorCLI is not installed": {
			behavior: "not-found",
			timeout:  10 * time.Second,
			wantErr:  "exit status 4 (stderr: storcli : not available in PATH.)",
		},
		"StorCLI does not answer": {
			behavior: "hang",
			timeout:  200 * time.Millisecond,
			wantErr:  "context deadline exceeded (stderr: )",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(fakeStorCLIEnv, tc.behavior)
			c := New()
			c.Timeout = confopt.Duration(tc.timeout)
			require.NoError(t, c.Init(t.Context()))
			assert.EqualError(t, c.Check(t.Context()),
				"query controllers: RunNDSudo: "+ndsudo+" storcli-controllers-info: "+tc.wantErr)
		})
	}
}
