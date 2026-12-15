// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
)

// fakeSmartctlEnv makes the test binary act as smartctl (see runFakeSmartctl) instead of running the tests.
const fakeSmartctlEnv = "NETDATA_SMARTCTL_TEST_FAKE"

func TestMain(m *testing.M) {
	if behavior, ok := os.LookupEnv(fakeSmartctlEnv); ok {
		os.Exit(runFakeSmartctl(behavior, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// runFakeSmartctl answers like `smartctl --json`. Behaviors:
//   - "exit=N": print smartctl JSON with the received arguments in smartctl.argv, exit status N, and an error message
//     when N has a fatal bit (0 or 1) set; then exit with N.
//   - "silent": exit 0 without output.
//   - "hang": sleep without output.
//   - "sat": act as ndsudo for a SATA device initially reported as SCSI.
func runFakeSmartctl(behavior string, args []string) int {
	switch behavior {
	case "sat":
		switch {
		case slices.Equal(args, []string{"smartctl-json-scan"}):
			fmt.Println(`{"smartctl":{"exit_status":0},"devices":[{"name":"/dev/sda","type":"scsi"}]}`)
		case slices.Equal(args, []string{"smartctl-json-sat-probe", "--deviceName", "/dev/sda", "--powerMode", "standby"}):
			fmt.Println(`{"smartctl":{"exit_status":0},"ata_smart_attributes":{"table":[{"id":233}]}}`)
		case slices.Equal(args, []string{"smartctl-json-device-info", "--deviceName", "/dev/sda", "--deviceType", "sat", "--powerMode", "standby"}):
			fmt.Println(`{"smartctl":{"exit_status":4},"device":{"name":"/dev/sda","type":"sat"},"temperature":{"current":32}}`)
			return 4
		default:
			return 1
		}
		return 0
	case "silent":
		return 0
	case "hang":
		time.Sleep(time.Minute)
		return 0
	}

	statusText, ok := strings.CutPrefix(behavior, "exit=")
	status, err := strconv.Atoi(statusText)
	if !ok || err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "unknown fake smartctl behavior %q\n", behavior)
		return 125
	}

	out := map[string]any{
		"argv":        append([]string{"smartctl"}, args...),
		"exit_status": status,
	}
	if status&0b11 != 0 {
		out["messages"] = []map[string]string{{"string": "fake smartctl failure", "severity": "error"}}
	}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]any{"smartctl": out}); err != nil {
		return 125
	}
	return status
}

func TestCollector_SATDiscoverySurvivesOptionalLogFailure(t *testing.T) {
	t.Setenv(fakeSmartctlEnv, "sat")
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	collr := New()
	collr.exec = newNdsudoSmartctlCli(30*time.Second, collr.Logger)

	out := newTestJob(t, collr).collect(t)
	assert.Equal(t, map[string]int64{"device_sda_type_sat_temperature/temperature": 32}, out.values)
	assert.Len(t, out.created, 1)
}

func TestDirectSmartctlCli(t *testing.T) {
	scan := func(open bool) func(*directSmartctlCli) (*gjson.Result, error) {
		return func(cli *directSmartctlCli) (*gjson.Result, error) { return cli.scan(open) }
	}
	deviceInfo := func(cli *directSmartctlCli) (*gjson.Result, error) {
		return cli.deviceInfo("/dev/sda", "sat", "standby")
	}
	deviceInfoArgv := []string{"smartctl", "--json", "--xall", "--device", "sat", "--nocheck", "standby", "/dev/sda"}

	tests := map[string]struct {
		fake    string
		timeout time.Duration
		run     func(*directSmartctlCli) (*gjson.Result, error)
		// wantArgv is the smartctl.argv of the returned result; nil means no result.
		wantArgv []string
		wantErr  bool
	}{
		"scan": {
			fake:     "exit=0",
			run:      scan(false),
			wantArgv: []string{"smartctl", "--json", "--scan"},
		},
		"scan open": {
			fake:     "exit=0",
			run:      scan(true),
			wantArgv: []string{"smartctl", "--json", "--scan", "--scan-open"},
		},
		"device info": {
			fake:     "exit=0",
			run:      deviceInfo,
			wantArgv: deviceInfoArgv,
		},
		"SAT probe excludes optional logs": {
			fake: "exit=0",
			run: func(cli *directSmartctlCli) (*gjson.Result, error) {
				return cli.probeSAT("/dev/sda", "standby")
			},
			wantArgv: []string{"smartctl", "--json", "--all", "--device", "sat", "--nocheck", "standby", "/dev/sda"},
		},
		"disk health status bits keep the output": {
			fake:     "exit=4",
			run:      deviceInfo,
			wantArgv: deviceInfoArgv,
		},
		"device open failure returns the output and the smartctl error": {
			fake:     "exit=2",
			run:      deviceInfo,
			wantArgv: deviceInfoArgv,
			wantErr:  true,
		},
		"command line error": {
			fake:    "exit=1",
			run:     scan(false),
			wantErr: true,
		},
		"no output": {
			fake:    "silent",
			run:     scan(false),
			wantErr: true,
		},
		"timeout": {
			fake:    "hang",
			timeout: 200 * time.Millisecond,
			run:     scan(false),
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(fakeSmartctlEnv, test.fake)
			timeout := test.timeout
			if timeout == 0 {
				timeout = 30 * time.Second
			}
			cli := newDirectSmartctlCli(os.Args[0], timeout, nil)

			start := time.Now()
			res, err := test.run(cli)
			// The fake hangs for a minute: returning well before that shows the timeout stopped it.
			assert.Less(t, time.Since(start), 20*time.Second)

			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			if test.wantArgv == nil {
				assert.Nil(t, res)
				return
			}
			require.NotNil(t, res)
			var argv []string
			for _, v := range res.Get("smartctl.argv").Array() {
				argv = append(argv, v.String())
			}
			assert.Equal(t, test.wantArgv, argv)
		})
	}
}
