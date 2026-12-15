// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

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

// fakeNVMeEnv makes the test binary act as ndsudo or nvme (see runFakeNVMe) instead of running the tests.
const fakeNVMeEnv = "NETDATA_NVME_TEST_FAKE"

func TestMain(m *testing.M) {
	if behavior, ok := os.LookupEnv(fakeNVMeEnv); ok {
		os.Exit(runFakeNVMe(behavior, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeNVMe answers the ndsudo commands and the direct nvme arguments the runners send, and fails on any other
// arguments. Behaviors:
//   - "ok": print a list with one namespace of /dev/nvme0 and its SMART log.
//   - "nvme-missing": answer as ndsudo does when nvme is not in its search path.
//   - "smart-log-fails": list as "ok", fail the SMART log read as nvme-cli does.
func runFakeNVMe(behavior string, args []string) int {
	if behavior == "nvme-missing" {
		_, _ = fmt.Fprintln(os.Stderr, "nvme : not available in PATH.")
		return 4
	}
	switch argv := strings.Join(args, " "); argv {
	case "nvme-list", "list --output-format=json":
		fmt.Print(`{"Devices":[{"DevicePath":"/dev/nvme0n1","ModelNumber":"fake model"}]}`)
		return 0
	case "nvme-smart-log --device /dev/nvme0", "smart-log /dev/nvme0 --output-format=json":
		if behavior == "smart-log-fails" {
			_, _ = fmt.Fprintln(os.Stderr, "fake: device unavailable")
			return 1
		}
		fmt.Print(`{"critical_warning":0,"temperature":310}`)
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unexpected arguments: %s\n", argv)
		return 125
	}
}

func TestNVMeCLI(t *testing.T) {
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Setenv(fakeNVMeEnv, "ok")

	for name, cli := range map[string]nvmeCLI{
		"ndsudo": &ndsudoNVMeCLI{
			timeout: 10 * time.Second,
		},
		"direct": &directNVMeCLI{
			nvmePath: os.Args[0],
			timeout:  10 * time.Second,
		},
	} {
		t.Run(name, func(t *testing.T) {
			list, err := cli.list()
			require.NoError(t, err)
			assert.Equal(t, &nvmeList{
				Devices: []nvmeListDevice{
					{
						DevicePath:  "/dev/nvme0n1",
						ModelNumber: "fake model",
					},
				},
			}, list)

			log, err := cli.smartLog("/dev/nvme0")
			require.NoError(t, err)
			assert.Equal(t, &nvmeSmartLog{
				CriticalWarning: criticalWarning{
					Value: "0",
				},
				Temperature: "310",
			}, log)
		})
	}
}

// The known errors on the integration page quote these messages.
func TestCollector_CheckErrorMessages(t *testing.T) {
	ndsudo := os.Args[0]
	t.Cleanup(ndexec.SetRunnerPathsForTests("", ndsudo))

	for name, test := range map[string]struct {
		fake    string
		wantErr string
	}{
		"nvme-cli missing": {
			fake:    "nvme-missing",
			wantErr: "exec nvme list: RunNDSudo: " + ndsudo + " nvme-list: exit status 4 (stderr: nvme : not available in PATH.)",
		},
		"smart log fails": {
			fake: "smart-log-fails",
			wantErr: `exec nvme smart-log for "/dev/nvme0": RunNDSudo: ` + ndsudo +
				" nvme-smart-log --device /dev/nvme0: exit status 1 (stderr: fake: device unavailable)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(fakeNVMeEnv, test.fake)
			c := New()
			c.cli = &ndsudoNVMeCLI{
				timeout: 10 * time.Second,
			}
			assert.EqualError(t, c.Check(t.Context()), test.wantErr)
		})
	}
}
