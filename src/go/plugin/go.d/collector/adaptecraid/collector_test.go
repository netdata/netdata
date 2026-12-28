// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package adaptecraid

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	path := collecttest.InstallFakeExecutable(t, "arcconf")

	c := New()
	c.Timeout = confopt.Duration(7 * time.Second)
	require.NoError(t, c.Init(t.Context()))

	var want arcconfCLI = &ndsudoArcconfCLI{
		Logger:  c.Logger,
		timeout: 7 * time.Second,
	}
	if runtime.GOOS == "windows" {
		want = &directArcconfCLI{
			Logger:      c.Logger,
			arcconfPath: path,
			timeout:     7 * time.Second,
		}
	}
	assert.Equal(t, want, c.arcconf)
}

func TestCollector_InitWithoutArcconf(t *testing.T) {
	for _, name := range []string{"PATH", "ProgramFiles", "ProgramFiles(x86)"} {
		t.Setenv(name, t.TempDir())
	}

	err := New().Init(t.Context())

	if runtime.GOOS == "windows" {
		assert.EqualError(t, err, "arcconf: executable not found in PATH (arcconf, ARCCONF) or default locations")
	} else {
		assert.NoError(t, err, "ndsudo looks for arcconf on every run")
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())

	c = newTestCollector(fixtureArcconf(t, "current", "current"))
	require.NoError(t, collectCycle(t.Context(), c))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		logical, physical string
		drives            int
	}{
		"old report format":     {"old", "old", 4},
		"current report format": {"current", "current", 6},
		"enclosure is skipped":  {"current", "with-enclosure", 12},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(fixtureArcconf(t, tc.logical, tc.physical))
			require.NoError(t, c.Check(t.Context()))
			assert.Empty(t, readings(t, c), "Check must not write metrics")

			require.NoError(t, collectCycle(t.Context(), c))

			want := map[string]float64{
				"logical_device_ok/0":       1,
				"logical_device_critical/0": 0,
			}
			for i := range tc.drives {
				number := strconv.Itoa(i)
				want["physical_device_ok/"+number] = 1
				want["physical_device_critical/"+number] = 0
				want["physical_device_smart_warnings/"+number] = 0
			}
			assert.Equal(t, want, readings(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectReadings(t *testing.T) {
	c := newTestCollector(&fakeArcconf{
		logical: []byte(logicalDeviceReport(2, "Optimal")),
		physical: []byte(physicalDeviceReport(2, "Online") + `S.M.A.R.T. warnings : 7
Temperature : 42 C/ 107 F
` + physicalDeviceReport(5, "Online") + `S.M.A.R.T. warnings : 0
Temperature : Not Supported
`),
	})

	require.NoError(t, collectCycle(t.Context(), c))

	assert.Equal(t, map[string]float64{
		"logical_device_ok/2":                   1,
		"logical_device_critical/2":             0,
		"physical_device_ok/2":                  1,
		"physical_device_critical/2":            0,
		"physical_device_smart_warnings/2":      7,
		"physical_device_temperature_celsius/2": 42,
		"physical_device_ok/5":                  1,
		"physical_device_critical/5":            0,
		"physical_device_smart_warnings/5":      0,
	}, readings(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

// The healthy states are those of the check_adaptec_raid monitoring plugin. Any other state is critical.
func TestCollector_CollectHealth(t *testing.T) {
	for _, tc := range []struct {
		device, state string
		healthy       bool
	}{
		{"logical", "Optimal", true},
		{"logical", "Degraded", false},
		{"logical", "", false},
		{"physical", "Online", true},
		{"physical", "Global Hot-Spare", true},
		{"physical", "Dedicated Hot-Spare", true},
		{"physical", "Pooled Hot-Spare", true},
		{"physical", "Hot Spare", true},
		{"physical", "Ready", true},
		{"physical", "Online (JBOD)", true},
		{"physical", "Raw (Pass Through)", true},
		{"physical", "Failed", false},
		{"physical", "Rebuilding", false},
		{"physical", "", false},
	} {
		t.Run(fmt.Sprintf("%s device %q", tc.device, tc.state), func(t *testing.T) {
			arcconf := &fakeArcconf{
				logical:  []byte(logicalDeviceReport(0, "Optimal")),
				physical: []byte(physicalDeviceReport(0, "Online")),
			}
			chart := "adaptecraid_logical_device_status_0"
			if tc.device == "logical" {
				arcconf.logical = []byte(logicalDeviceReport(0, tc.state))
			} else {
				arcconf.physical = []byte(physicalDeviceReport(0, tc.state))
				chart = "adaptecraid_physical_device_state_0"
			}
			c := newTestCollector(arcconf)

			want := map[string]float64{"ok": 0, "critical": 1}
			if tc.healthy {
				want = map[string]float64{"ok": 1, "critical": 0}
			}
			assert.Equal(t, want, chartValues(collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)))[chart])
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	logical := []byte(logicalDeviceReport(0, "Optimal"))

	for name, tc := range map[string]struct {
		arcconf fakeArcconf
		wantErr string
	}{
		"logical devices command fails": {
			arcconf: fakeArcconf{
				logicalErr: errors.New("command failed"),
			},
			wantErr: "read logical devices: command failed",
		},
		"no logical devices": {
			arcconf: fakeArcconf{
				logical: []byte("Controllers found: 1\n"),
			},
			wantErr: "read logical devices: no logical devices found",
		},
		"physical devices command fails": {
			arcconf: fakeArcconf{
				logical:     logical,
				physicalErr: errors.New("command failed"),
			},
			wantErr: "read physical devices: command failed",
		},
		"no physical devices": {
			arcconf: fakeArcconf{
				logical:  logical,
				physical: []byte("Controllers found: 1\n"),
			},
			wantErr: "read physical devices: no physical devices found",
		},
		"only an enclosure": {
			arcconf: fakeArcconf{
				logical:  logical,
				physical: []byte("Device #0\nDevice is an Enclosure Services Device\nState : Online\n"),
			},
			wantErr: "read physical devices: no physical devices found",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.arcconf)

			assert.EqualError(t, c.Check(t.Context()), tc.wantErr)
			assert.EqualError(t, collectCycle(t.Context(), c), tc.wantErr)
			assert.Empty(t, readings(t, c))
		})
	}
}

func TestCollector_CollectRecoversAfterFailure(t *testing.T) {
	arcconf := &fakeArcconf{
		logical:  []byte(logicalDeviceReport(0, "Optimal")),
		physical: []byte(physicalDeviceReport(0, "Online")),
	}
	c := newTestCollector(arcconf)
	require.NoError(t, collectCycle(t.Context(), c))

	arcconf.logical = []byte(logicalDeviceReport(0, "Degraded"))
	arcconf.physicalErr = errors.New("command failed")
	require.ErrorIs(t, collectCycle(t.Context(), c), arcconf.physicalErr)

	arcconf.physicalErr = nil
	require.NoError(t, collectCycle(t.Context(), c))
	got := readings(t, c)
	assert.Equal(t, 1.0, got["logical_device_critical/0"])
	assert.Equal(t, 1.0, got["physical_device_ok/0"])
}

func TestCollector_CollectStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	arcconf := fixtureArcconf(t, "current", "current")
	arcconf.onLogical = cancel
	c := newTestCollector(arcconf)

	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, 1, arcconf.runs, "no arcconf run after the cancellation")

	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, 1, arcconf.runs, "no arcconf run with a canceled context")
}

func newTestCollector(arcconf arcconfCLI) *Collector {
	c := New()
	c.arcconf = arcconf
	return c
}

// fakeArcconf returns fixed reports or errors.
type fakeArcconf struct {
	logical, physical       []byte
	logicalErr, physicalErr error

	onLogical func()
	runs      int
}

func (f *fakeArcconf) logicalDevices() ([]byte, error) {
	f.runs++
	if f.onLogical != nil {
		f.onLogical()
	}
	return f.logical, f.logicalErr
}

func (f *fakeArcconf) physicalDevices() ([]byte, error) {
	f.runs++
	return f.physical, f.physicalErr
}

func fixtureArcconf(t *testing.T, logical, physical string) *fakeArcconf {
	t.Helper()
	return &fakeArcconf{
		logical:  readFile(t, "testdata/getconfig-ld-"+logical+".txt"),
		physical: readFile(t, "testdata/getconfig-pd-"+physical+".txt"),
	}
}

func logicalDeviceReport(number int, status string) string {
	return fmt.Sprintf(`Logical Device number %d
Logical Device name : volume
RAID level : 5
Status of Logical Device : %s
`, number, status)
}

// physicalDeviceReport has no readings, so a test can append them.
func physicalDeviceReport(number int, state string) string {
	return fmt.Sprintf(`Device #%d
Device is a Hard drive
State : %s
Reported Location : bay 1
Vendor : ATA
Model : disk
`, number, state)
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// readings returns the values of the last successful collection by metric name and device number.
func readings(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	got := make(map[string]float64)
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		number, ok := labels.Get("ld_number")
		if !ok {
			number, ok = labels.Get("pd_number")
		}
		require.True(t, ok, name)
		got[name+"/"+number] = value
	})
	return got
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
