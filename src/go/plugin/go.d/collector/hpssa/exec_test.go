// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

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

// fakeSsacliEnv makes the test binary act as ndsudo or ssacli (see runFakeSsacli) instead of running the tests.
const fakeSsacliEnv = "NETDATA_HPSSA_TEST_FAKE"

func TestMain(m *testing.M) {
	if behavior, ok := os.LookupEnv(fakeSsacliEnv); ok {
		os.Exit(runFakeSsacli(behavior, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeSsacli answers the ndsudo command and the direct ssacli arguments the runners send, and fails on any other
// arguments. Behaviors:
//   - "ok": print the name of the report.
//   - "not-found": answer as ndsudo does when ssacli is not in its search path.
//   - "hang": do not answer.
func runFakeSsacli(behavior string, args []string) int {
	switch behavior {
	case "not-found":
		_, _ = fmt.Fprintln(os.Stderr, "ssacli : not available in PATH.")
		return 4
	case "hang":
		time.Sleep(30 * time.Second)
		return 0
	}
	switch argv := strings.Join(args, " "); argv {
	case "ssacli-controllers-info", "ctrl all show config detail":
		fmt.Print("config report")
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %s\n", argv)
		return 125
	}
}

func TestSsacli(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeSsacliEnv, "ok")

	for name, cli := range map[string]ssacli{
		"ndsudo": &ndsudoSsacli{
			timeout: 10 * time.Second,
		},
		"direct": &directSsacli{
			binaryPath: os.Args[0],
			timeout:    10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			report, err := cli.showConfig()
			require.NoError(t, err)
			assert.Equal(t, "config report", string(report))
		})
	}
}

// The known errors on the integration page quote these messages.
func TestCollector_CheckErrors(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ssacli runs through ndsudo only on Linux and BSD")
	}
	ndsudo := os.Args[0]
	t.Cleanup(ndexec.SetRunnerPathsForTests("", ndsudo))

	for name, tc := range map[string]struct {
		behavior string
		timeout  time.Duration
		wantErr  string
	}{
		"ssacli is not installed": {
			behavior: "not-found",
			timeout:  10 * time.Second,
			wantErr:  "exit status 4 (stderr: ssacli : not available in PATH.)",
		},
		"ssacli does not answer": {
			behavior: "hang",
			timeout:  200 * time.Millisecond,
			wantErr:  "context deadline exceeded (stderr: )",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(fakeSsacliEnv, tc.behavior)
			c := New()
			c.Timeout = confopt.Duration(tc.timeout)
			require.NoError(t, c.Init(t.Context()))
			assert.EqualError(t, c.Check(t.Context()),
				"query controllers: RunNDSudo: "+ndsudo+" ssacli-controllers-info: "+tc.wantErr)
		})
	}
}
