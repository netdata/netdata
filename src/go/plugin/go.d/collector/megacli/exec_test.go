// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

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

// fakeMegaCLIEnv makes the test binary act as ndsudo or MegaCLI (see runFakeMegaCLI) instead of running the tests.
const fakeMegaCLIEnv = "NETDATA_MEGACLI_TEST_FAKE"

func TestMain(m *testing.M) {
	if behavior, ok := os.LookupEnv(fakeMegaCLIEnv); ok {
		os.Exit(runFakeMegaCLI(behavior, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeMegaCLI answers the ndsudo commands and the direct MegaCLI arguments the runners send, and fails on any
// other arguments. Behaviors:
//   - "ok": print the name of the report.
//   - "not-found": answer as ndsudo does when MegaCLI is not in its search path.
//   - "hang": do not answer.
func runFakeMegaCLI(behavior string, args []string) int {
	switch behavior {
	case "not-found":
		_, _ = fmt.Fprintln(os.Stderr, "megacli MegaCli MegaCli64 : not available in PATH.")
		return 4
	case "hang":
		time.Sleep(30 * time.Second)
		return 0
	}
	switch argv := strings.Join(args, " "); argv {
	case "megacli-disk-info", "-LDPDInfo -aAll -NoLog":
		fmt.Print("adapter report")
		return 0
	case "megacli-battery-info", "-AdpBbuCmd -aAll -NoLog":
		fmt.Print("BBU report")
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %s\n", argv)
		return 125
	}
}

func TestMegaCLI(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeMegaCLIEnv, "ok")

	for name, cli := range map[string]megaCLI{
		"ndsudo": &ndsudoMegaCLI{
			timeout: 10 * time.Second,
		},
		"direct": &directMegaCLI{
			binaryPath: os.Args[0],
			timeout:    10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			output, err := cli.listAdapters()
			require.NoError(t, err)
			assert.Equal(t, "adapter report", string(output))

			output, err = cli.listBBUs()
			require.NoError(t, err)
			assert.Equal(t, "BBU report", string(output))
		})
	}
}

// The known errors on the integration page quote these messages.
func TestCollector_CheckErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("MegaCLI runs through ndsudo only on Linux and BSD")
	}
	ndsudo := os.Args[0]
	t.Cleanup(ndexec.SetRunnerPathsForTests("", ndsudo))

	for name, tc := range map[string]struct {
		behavior string
		timeout  time.Duration
		wantErr  string
	}{
		"MegaCLI is not installed": {
			behavior: "not-found",
			timeout:  10 * time.Second,
			wantErr:  "exit status 4 (stderr: megacli MegaCli MegaCli64 : not available in PATH.)",
		},
		"MegaCLI does not answer": {
			behavior: "hang",
			timeout:  200 * time.Millisecond,
			wantErr:  "context deadline exceeded (stderr: )",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(fakeMegaCLIEnv, tc.behavior)
			c := New()
			c.Timeout = confopt.Duration(tc.timeout)
			require.NoError(t, c.Init(t.Context()))
			assert.EqualError(t, c.Check(t.Context()),
				"query adapters and physical drives: RunNDSudo: "+ndsudo+" megacli-disk-info: "+tc.wantErr)
		})
	}
}
