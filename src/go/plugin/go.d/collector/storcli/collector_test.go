// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package storcli

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	//go:embed testdata/config.json
	dataConfigJSON []byte
	//go:embed testdata/config.yaml
	dataConfigYAML []byte
	//go:embed testdata/megaraid-controllers-info.json
	dataMegaRAIDControllers []byte
	//go:embed testdata/megaraid-drives-info.json
	dataMegaRAIDDrives []byte
	//go:embed testdata/mpt3sas-controllers-info.json
	dataSASControllers []byte
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	// Only Windows looks for the binary in Init.
	collecttest.InstallFakeExecutable(t, "storcli")
	require.NoError(t, New().Init(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())

	c = newTestCollector(&fakeStorCLI{
		controllers: dataSASControllers,
	})
	require.NoError(t, collectCycle(t.Context(), t, c))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		cli              fakeStorCLI
		wantDriveQueries int
		wantErr          string
	}{
		"MegaRAID controller with drives": {
			cli: fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drives:      dataMegaRAIDDrives,
			},
			wantDriveQueries: 1,
		},
		"MegaRAID controller without drives": {
			cli: fakeStorCLI{
				controllers: bytes.ReplaceAll(dataMegaRAIDControllers, []byte(`"PD LIST"`), []byte(`"Other"`)),
			},
		},
		"SAS HBA": {
			cli: fakeStorCLI{
				controllers: dataSASControllers,
			},
		},
		"failed controllers query": {
			cli: fakeStorCLI{
				controllersErr: errors.New("query failed"),
			},
			wantErr: "query controllers: query failed",
		},
		"no output": {
			wantErr: "query controllers: StorCLI returned no output",
		},
		"output is not JSON": {
			cli: fakeStorCLI{
				controllers: []byte("Failure"),
			},
			wantErr: "query controllers: decode the StorCLI output: invalid character 'F' looking for beginning of value",
		},
		"no replies": {
			cli: fakeStorCLI{
				controllers: output(),
			},
			wantErr: "query controllers: StorCLI reported no controllers",
		},
		"StorCLI failure": {
			cli: fakeStorCLI{
				controllers: output(`{"Command Status":{"Status":"Failure","Description":"No Controller found"}}`),
			},
			wantErr: `query controllers: StorCLI reported status "Failure", description "No Controller found"`,
		},
		"StorCLI failure on all controllers": {
			cli: fakeStorCLI{
				controllers: output(failedReply(0, "None"), failedReply(1, "Un-supported Command")),
			},
			wantErr: `query controllers: StorCLI reported status "Failure", description "None"; ` +
				`StorCLI reported status "Failure", description "Un-supported Command"`,
		},
		"unsupported driver": {
			cli: fakeStorCLI{
				controllers: bytes.ReplaceAll(dataSASControllers, []byte("mpt3sas"), []byte("mpi3mr")),
			},
			wantErr: `unsupported controller driver "mpi3mr"`,
		},
		"failed drives query": {
			cli: fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drivesErr:   errors.New("query failed"),
			},
			wantDriveQueries: 1,
			wantErr:          "query physical drives: query failed",
		},
		"StorCLI failure in the drives query": {
			cli: fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drives:      output(failedReply(0, "No drive found!")),
			},
			wantDriveQueries: 1,
		},
		"drive without state": {
			cli: fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drives:      bytes.ReplaceAll(dataMegaRAIDDrives, []byte("/s3 State"), []byte("/s3 Other")),
			},
			wantDriveQueries: 1,
			wantErr:          `query physical drives: StorCLI output has no section "Drive /c0/e252/s3 State"`,
		},
		"drive without summary": {
			cli: fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drives: output(`{"Command Status":{"Status":"Success"},"Response Data":{
					"Drive /c0/e252/s0":[],"Drive /c0/e252/s0 - Detailed Information":{}}}`),
			},
			wantDriveQueries: 1,
			wantErr:          `query physical drives: StorCLI output section "Drive /c0/e252/s0" is empty`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.cli)
			err := c.Check(t.Context())
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.wantDriveQueries, tc.cli.driveQueries)
			assert.Empty(t, deviceReadings(c), "Check must not publish readings")
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	healthyDrive := func(temperature float64) map[string]float64 {
		return map[string]float64{
			"phys_drive_errors_media":               0,
			"phys_drive_errors_other":               0,
			"phys_drive_errors_predictive_failures": 0,
			"phys_drive_smart_alert_active":         0,
			"phys_drive_smart_alert_inactive":       1,
			"phys_drive_temperature":                temperature,
		}
	}

	for name, tc := range map[string]struct {
		cli  fakeStorCLI
		want map[string]map[string]float64
	}{
		"MegaRAID controller": {
			cli: fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drives:      dataMegaRAIDDrives,
			},
			want: map[string]map[string]float64{
				"controller 0": megaRAIDReadings(
					"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
				),
				"controller 0 BBU 0":  {"bbu_temperature": 34},
				"controller 0 slot 0": healthyDrive(28),
				"controller 0 slot 1": healthyDrive(27),
				"controller 0 slot 3": healthyDrive(28),
				"controller 0 slot 4": healthyDrive(28),
				"controller 0 slot 5": healthyDrive(28),
				"controller 0 slot 7": healthyDrive(28),
			},
		},
		"drive with errors": {
			cli: fakeStorCLI{
				controllers: output(megaRAIDReply(0)),
				drives:      output(drivesReply(0, "drive1")),
			},
			want: map[string]map[string]float64{
				"controller 0": megaRAIDReadings(
					"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
				),
				"controller 0 BBU 0": {"bbu_temperature": 34},
				"controller 0 slot 0": {
					"phys_drive_errors_media":               3,
					"phys_drive_errors_other":               5,
					"phys_drive_errors_predictive_failures": 7,
					"phys_drive_smart_alert_active":         1,
					"phys_drive_smart_alert_inactive":       0,
					"phys_drive_temperature":                28,
				},
			},
		},
		"SAS HBA": {
			cli: fakeStorCLI{
				controllers: dataSASControllers,
			},
			want: map[string]map[string]float64{
				"controller 0": {
					"controller_health_healthy":   1,
					"controller_health_unhealthy": 0,
					"controller_roc_temperature":  44,
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.cli)
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, tc.want, deviceReadings(c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_ControllerStatus(t *testing.T) {
	for name, tc := range map[string]struct {
		driver    string
		status    string
		bbuStatus int
		want      map[string]float64
	}{
		"optimal": {
			driver: "megaraid_sas",
			status: "Optimal",
			want: megaRAIDReadings(
				"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
			),
		},
		"degraded": {
			driver: "megaraid_sas",
			status: "Degraded",
			want: megaRAIDReadings(
				"controller_health_unhealthy", "controller_status_degraded", "controller_bbu_status_healthy",
			),
		},
		"partially degraded in upper case": {
			driver: "megaraid_sas",
			status: "PARTIALLY_DEGRADED",
			want: megaRAIDReadings(
				"controller_health_unhealthy", "controller_status_partially_degraded", "controller_bbu_status_healthy",
			),
		},
		"failed": {
			driver: "megaraid_sas",
			status: "Failed",
			want: megaRAIDReadings(
				"controller_health_unhealthy", "controller_status_failed", "controller_bbu_status_healthy",
			),
		},
		"status without a state of its own": {
			driver: "megaraid_sas",
			status: "Needs Attention",
			want:   megaRAIDReadings("controller_health_unhealthy", "controller_bbu_status_healthy"),
		},
		"charging BBU": {
			driver:    "megaraid_sas",
			status:    "Optimal",
			bbuStatus: 8,
			want: megaRAIDReadings(
				"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
			),
		},
		"BBU status 4096": {
			driver:    "megaraid_sas",
			status:    "Optimal",
			bbuStatus: 4096,
			want: megaRAIDReadings(
				"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
			),
		},
		"BBU that needs attention": {
			driver:    "megaraid_sas",
			status:    "Optimal",
			bbuStatus: 32,
			want: megaRAIDReadings(
				"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_unhealthy",
			),
		},
		"SAS HBA": {
			driver: "mpt3sas",
			status: "OK",
			want: map[string]float64{
				"controller_health_healthy":   1,
				"controller_health_unhealthy": 0,
			},
		},
		"failed SAS HBA": {
			driver: "mpt3sas",
			status: "Failed",
			want: map[string]float64{
				"controller_health_healthy":   0,
				"controller_health_unhealthy": 1,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&fakeStorCLI{
				controllers: output(fmt.Sprintf(`{
					"Command Status":{"Status":"Success"},
					"Response Data":{
						"Version":{"Driver Name":%q},
						"Status":{"Controller Status":%q,"BBU Status":%d}
					}
				}`, tc.driver, tc.status, tc.bbuStatus)),
			})
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, map[string]map[string]float64{
				"controller 0": tc.want,
			}, deviceReadings(c))
		})
	}
}

func TestCollector_ControllerWithoutBBU(t *testing.T) {
	c := newTestCollector(&fakeStorCLI{
		controllers: output(`{
			"Command Status":{"Status":"Success"},
			"Response Data":{
				"Version":{"Driver Name":"megaraid_sas"},
				"Status":{"BBU Status":"NA","Controller Status":"Optimal"},
				"HwCfg":{"BBU":"Absent"}
			}
		}`),
	})
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, map[string]map[string]float64{
		"controller 0": megaRAIDReadings(
			"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_na",
		),
	}, deviceReadings(c))
}

// The driver of a controller depends on the operating system.
func TestCollector_ControllerDrivers(t *testing.T) {
	for name, tc := range map[string]struct {
		drivers []string
		reply   string
		want    map[string]map[string]float64
	}{
		"MegaRAID": {
			drivers: []string{
				"megaraid_sas",  // Linux
				"mrsas",         // FreeBSD
				"megasas2.sys",  // Windows
				"megasas35.sys", // Windows
				"PercSas3.sys",  // Windows, Dell PERC
			},
			reply: megaRAIDReply(0),
			want: map[string]map[string]float64{
				"controller 0": megaRAIDReadings(
					"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
				),
				"controller 0 BBU 0": {"bbu_temperature": 34},
			},
		},
		"HBA": {
			drivers: []string{
				"mpt3sas",      // Linux
				"mpr",          // FreeBSD
				"lsi_sas3.sys", // Windows
				"ItSas35",      // Windows
			},
			reply: sasReply(0),
			want: map[string]map[string]float64{
				"controller 0": {
					"controller_health_healthy":   1,
					"controller_health_unhealthy": 0,
					"controller_roc_temperature":  44,
				},
			},
		},
	} {
		for _, driver := range tc.drivers {
			t.Run(name+" "+driver, func(t *testing.T) {
				reply := strings.NewReplacer("megaraid_sas", driver, "mpt3sas", driver).Replace(tc.reply)
				c := newTestCollector(&fakeStorCLI{
					controllers: output(reply),
					drives:      output(drivesReply(0)),
				})
				require.NoError(t, collectCycle(t.Context(), t, c))
				assert.Equal(t, tc.want, deviceReadings(c))
			})
		}
	}
}

// What StorCLI reports about an HBA depends on its version.
func TestCollector_HBAReportVersions(t *testing.T) {
	for name, tc := range map[string]struct {
		old, new string // what differs from a report with all readings
		want     map[string]float64
	}{
		"no controller status": {
			old: `"Controller Status":"OK"`,
			new: `"Package Stamp Mismatch":"No"`,
			want: map[string]float64{
				"controller_health_healthy":   gap,
				"controller_health_unhealthy": gap,
				"controller_roc_temperature":  44,
			},
		},
		"misspelled temperature field": {
			old: "Celsius",
			new: "Celcius",
			want: map[string]float64{
				"controller_health_healthy":   1,
				"controller_health_unhealthy": 0,
				"controller_roc_temperature":  44,
			},
		},
		"no temperature": {
			old: `,"ROC temperature(Degree Celsius)":44`,
			want: map[string]float64{
				"controller_health_healthy":   1,
				"controller_health_unhealthy": 0,
				"controller_roc_temperature":  gap,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			reply := sasReply(0)
			require.Contains(t, reply, tc.old)
			c := newTestCollector(&fakeStorCLI{
				controllers: output(strings.Replace(reply, tc.old, tc.new, 1)),
			})
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, map[string]map[string]float64{
				"controller 0": tc.want,
			}, deviceReadings(c))
		})
	}
}

func TestCollector_MixedControllers(t *testing.T) {
	healthyMegaRAID := megaRAIDReadings(
		"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
	)

	for name, tc := range map[string]struct {
		cli  fakeStorCLI
		want map[string]map[string]float64
	}{
		"MegaRAID controller first": {
			cli: fakeStorCLI{
				controllers: output(megaRAIDReply(0), sasReply(1)),
				drives:      output(drivesReply(0, "drive1"), failedReply(1, "No Enclosure found.")),
			},
			want: map[string]map[string]float64{
				"controller 0":        healthyMegaRAID,
				"controller 0 BBU 0":  {"bbu_temperature": 34},
				"controller 0 slot 0": driveReadings,
				"controller 1":        healthyHBAReadings,
			},
		},
		"SAS HBA first": {
			cli: fakeStorCLI{
				controllers: output(sasReply(0), megaRAIDReply(1)),
				drives:      output(failedReply(0, "No Enclosure found."), drivesReply(1, "drive1")),
			},
			want: map[string]map[string]float64{
				"controller 0":        healthyHBAReadings,
				"controller 1":        healthyMegaRAID,
				"controller 1 BBU 0":  {"bbu_temperature": 34},
				"controller 1 slot 0": driveReadings,
			},
		},
		"unsupported controller first": {
			cli: fakeStorCLI{
				controllers: output(strings.Replace(sasReply(0), "mpt3sas", "mpi3mr", 1), sasReply(1)),
			},
			want: map[string]map[string]float64{
				"controller 1": healthyHBAReadings,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.cli)
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, tc.want, deviceReadings(c))
		})
	}
}

// A controller without drives does not hide the drives of the others.
func TestCollector_ControllersWithoutDrives(t *testing.T) {
	withoutDrives := strings.Replace(megaRAIDReply(0), `"PD LIST":[{}]`, `"PD LIST":[]`, 1)
	c := newTestCollector(&fakeStorCLI{
		controllers: output(withoutDrives, megaRAIDReply(1)),
		drives:      output(failedReply(0, "No drive found!"), drivesReply(1, "drive1")),
	})
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, driveReadings, deviceReadings(c)["controller 1 slot 0"])
}

func TestCollector_MissingReadings(t *testing.T) {
	cli := &fakeStorCLI{
		controllers: output(megaRAIDReply(0)),
		drives:      output(drivesReply(0, "drive1")),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))

	cli.controllers = bytes.ReplaceAll(cli.controllers, []byte(`"BBU Status":0,`), nil)
	cli.controllers = bytes.ReplaceAll(cli.controllers, []byte(`"34C"`), []byte(`"N/A"`))
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`"Media Error Count":3`), []byte(`"Media Error Count":"N/A"`))
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`" 28C (82.40 F)"`), []byte(`"N/A"`))
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, map[string]map[string]float64{
		"controller 0": {
			"controller_health_healthy":            1,
			"controller_health_unhealthy":          0,
			"controller_status_optimal":            1,
			"controller_status_degraded":           0,
			"controller_status_partially_degraded": 0,
			"controller_status_failed":             0,
			"controller_bbu_status_healthy":        gap,
			"controller_bbu_status_unhealthy":      gap,
			"controller_bbu_status_na":             gap,
		},
		"controller 0 BBU 0": {"bbu_temperature": gap},
		"controller 0 slot 0": {
			"phys_drive_errors_media":               gap,
			"phys_drive_errors_other":               5,
			"phys_drive_errors_predictive_failures": 7,
			"phys_drive_smart_alert_active":         1,
			"phys_drive_smart_alert_inactive":       0,
			"phys_drive_temperature":                gap,
		},
	}, deviceReadings(c))
}

// The first report decides whether a controller or a drive has a temperature chart.
func TestCollector_TemperatureUnknownAtDetection(t *testing.T) {
	for name, tc := range map[string]struct {
		cli        fakeStorCLI
		old, new   string // what changes in the output after the first report
		device     string
		metric     string
		wantCharts bool
	}{
		"ROC sensor appears": {
			cli: fakeStorCLI{
				controllers: bytes.ReplaceAll(dataSASControllers, []byte(`"Present"`), []byte(`"Absent"`)),
			},
			old:    `"Absent"`,
			new:    `"Present"`,
			device: "controller 0",
			metric: "controller_roc_temperature",
		},
		"ROC sensor disappears": {
			cli: fakeStorCLI{
				controllers: dataSASControllers,
			},
			old:        `"Present"`,
			new:        `"Absent"`,
			device:     "controller 0",
			metric:     "controller_roc_temperature",
			wantCharts: true,
		},
		"drive temperature appears": {
			cli: fakeStorCLI{
				controllers: output(megaRAIDReply(0)),
				drives:      bytes.ReplaceAll(output(drivesReply(0, "drive1")), []byte(" 28C (82.40 F)"), []byte("N/A")),
			},
			old:    "N/A",
			new:    " 28C (82.40 F)",
			device: "controller 0 slot 0",
			metric: "phys_drive_temperature",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.cli)
			require.NoError(t, c.Check(t.Context()))

			tc.cli.controllers = bytes.ReplaceAll(tc.cli.controllers, []byte(tc.old), []byte(tc.new))
			tc.cli.drives = bytes.ReplaceAll(tc.cli.drives, []byte(tc.old), []byte(tc.new))
			require.NoError(t, collectCycle(t.Context(), t, c))
			readings := deviceReadings(c)[tc.device]
			require.NotEmpty(t, readings)
			if tc.wantCharts {
				assert.Equal(t, gap, readings[tc.metric])
			} else {
				assert.NotContains(t, readings, tc.metric)
			}
		})
	}
}

// A controller that StorCLI cannot read is unhealthy and has no other readings.
func TestCollector_FailedController(t *testing.T) {
	failedMegaRAID := megaRAIDReadings("controller_health_unhealthy")
	for metric := range failedMegaRAID {
		if !strings.HasPrefix(metric, "controller_health_") {
			failedMegaRAID[metric] = gap
		}
	}
	failedHBA := map[string]float64{
		"controller_health_healthy":   0,
		"controller_health_unhealthy": 1,
		"controller_roc_temperature":  gap,
	}

	for name, tc := range map[string]struct {
		healthy, failed []byte // the output of the controllers query before and after the failure
		want            map[string]map[string]float64
	}{
		"first controller": {
			healthy: output(megaRAIDReply(0), sasReply(1)),
			failed:  output(failedReply(0, "None"), sasReply(1)),
			want: map[string]map[string]float64{
				"controller 0":       failedMegaRAID,
				"controller 0 BBU 0": {"bbu_temperature": gap},
				"controller 1":       healthyHBAReadings,
			},
		},
		"later controller": {
			healthy: output(sasReply(0), sasReply(1)),
			failed:  output(sasReply(0), failedReply(1, "None")),
			want: map[string]map[string]float64{
				"controller 0": healthyHBAReadings,
				"controller 1": failedHBA,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeStorCLI{
				controllers: tc.healthy,
				drives:      output(drivesReply(0)),
			}
			c := newTestCollector(cli)
			require.NoError(t, c.Check(t.Context()))

			cli.controllers = tc.failed
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, tc.want, deviceReadings(c))
		})
	}
}

// Controllers keep their readings if StorCLI cannot read the drives of any controller.
func TestCollector_FailedDriveReplies(t *testing.T) {
	cli := &fakeStorCLI{
		controllers: output(sasReply(0), megaRAIDReply(1)),
		drives:      output(failedReply(0, "No Enclosure found."), drivesReply(1, "drive1")),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))

	cli.drives = output(failedReply(0, "No Enclosure found."), failedReply(1, "No drive found!"))
	require.NoError(t, collectCycle(t.Context(), t, c))
	driveGaps := make(map[string]float64)
	for metric := range driveReadings {
		driveGaps[metric] = gap
	}
	assert.Equal(t, map[string]map[string]float64{
		"controller 0": healthyHBAReadings,
		"controller 1": megaRAIDReadings(
			"controller_health_healthy", "controller_status_optimal", "controller_bbu_status_healthy",
		),
		"controller 1 BBU 0":  {"bbu_temperature": 34},
		"controller 1 slot 0": driveGaps,
	}, deviceReadings(c))
}

// A controller that StorCLI could not read from the start gets its labels and the rest of its charts when it recovers.
func TestCollector_ControllerFailedFromStart(t *testing.T) {
	cli := &fakeStorCLI{
		controllers: output(sasReply(0), failedReply(1, "None")),
	}
	c := newTestCollector(cli)
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, map[string]float64{
		"controller_health_healthy":   0,
		"controller_health_unhealthy": 1,
	}, deviceReadings(c)["controller 1"])

	cli.controllers = output(sasReply(0), sasReply(1))
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, healthyHBAReadings, deviceReadings(c)["controller 1"])
	healthy, ok := c.MetricStore().Read(metrix.ReadFlatten()).Value("controller_health_healthy", metrix.Labels{
		"controller_number":         "1",
		"model":                     "HBA 9400-8i",
		"driver_name":               "mpt3sas",
		metrix.MeasureSetFieldLabel: "healthy",
	})
	require.True(t, ok)
	assert.Equal(t, 1.0, healthy)
}

// A drive with two paths is reported by two controllers. It has one set of charts, from the first of them.
func TestCollector_DriveBehindTwoControllers(t *testing.T) {
	cli := &fakeStorCLI{
		controllers: output(megaRAIDReply(0), megaRAIDReply(1)),
		drives:      output(drivesReply(0, "shared"), drivesReply(1, "shared", "drive2")),
	}
	c := newTestCollector(cli)
	require.NoError(t, collectCycle(t.Context(), t, c))
	devices := deviceReadings(c)
	assert.Equal(t, 28.0, devices["controller 0 slot 0"]["phys_drive_temperature"])
	assert.NotContains(t, devices, "controller 1 slot 0")
	assert.Equal(t, 28.0, devices["controller 1 slot 1"]["phys_drive_temperature"])

	cli.drives = output(drivesReply(1, "shared", "drive2"))
	require.NoError(t, collectCycle(t.Context(), t, c))
	devices = deviceReadings(c)
	assert.Equal(t, gap, devices["controller 0 slot 0"]["phys_drive_temperature"])
	assert.NotContains(t, devices, "controller 1 slot 0")
	assert.Equal(t, 28.0, devices["controller 1 slot 1"]["phys_drive_temperature"])
}

func TestCollector_DriveWithoutWWN(t *testing.T) {
	c := newTestCollector(&fakeStorCLI{
		controllers: output(megaRAIDReply(0)),
		drives:      output(drivesReply(0, "drive1", "")),
	})
	require.NoError(t, collectCycle(t.Context(), t, c))
	devices := deviceReadings(c)
	assert.Contains(t, devices, "controller 0 slot 0")
	assert.NotContains(t, devices, "controller 0 slot 1")
}

// A failed poll does not decide the labels of the hardware it saw.
func TestCollector_FailedDrivesQuery(t *testing.T) {
	cli := &fakeStorCLI{
		controllers: bytes.ReplaceAll(output(megaRAIDReply(0)), []byte("MegaRAID 9361-8i"), []byte("Unknown")),
		drives:      output(drivesReply(0, "drive1")),
		drivesErr:   errors.New("query failed"),
	}
	c := newTestCollector(cli)
	require.ErrorIs(t, collectCycle(t.Context(), t, c), cli.drivesErr)
	assert.Empty(t, deviceReadings(c))

	cli.controllers, cli.drivesErr = output(megaRAIDReply(0)), nil
	require.NoError(t, collectCycle(t.Context(), t, c))
	models := make(map[string]bool)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(_ string, labels metrix.LabelView, _ float64) {
		if _, ok := labels.Get("driver_name"); ok {
			model, _ := labels.Get("model")
			models[model] = true
		}
	})
	assert.Equal(t, map[string]bool{
		"MegaRAID 9361-8i": true,
	}, models)
}

func TestCollector_Cancellation(t *testing.T) {
	for name, tc := range map[string]struct {
		cancelOn              string
		queryErr              error
		wantControllerQueries int
		wantDriveQueries      int
	}{
		"before the queries": {
			cancelOn: "start",
		},
		"during the controllers query": {
			cancelOn:              "controllers",
			wantControllerQueries: 1,
		},
		"during the drives query": {
			cancelOn:              "drives",
			wantControllerQueries: 1,
			wantDriveQueries:      1,
		},
		"during the drives query, which fails": {
			cancelOn:              "drives",
			queryErr:              errors.New("query failed"),
			wantControllerQueries: 1,
			wantDriveQueries:      1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cli := &fakeStorCLI{
				controllers: dataMegaRAIDControllers,
				drives:      dataMegaRAIDDrives,
				drivesErr:   tc.queryErr,
			}
			switch tc.cancelOn {
			case "start":
				cancel()
			case "controllers":
				cli.onControllerQuery = cancel
			case "drives":
				cli.onDriveQuery = cancel
			}
			c := newTestCollector(cli)
			require.ErrorIs(t, collectCycle(ctx, t, c), context.Canceled)
			assert.Equal(t, tc.wantControllerQueries, cli.controllerQueries)
			assert.Equal(t, tc.wantDriveQueries, cli.driveQueries)
			assert.Empty(t, deviceReadings(c))
		})
	}
}

func newTestCollector(cli storCLI) *Collector {
	c := New()
	c.cli = cli
	return c
}

func collectCycle(ctx context.Context, t *testing.T, c *Collector) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// gap stands for NaN, which is not equal to itself.
const gap = -1.0

// deviceReadings returns the published readings by controller, BBU ("controller 0 BBU 0") and drive
// ("controller 0 slot 0").
func deviceReadings(c *Collector) map[string]map[string]float64 {
	devices := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(
		func(name string, labels metrix.LabelView, value float64) {
			controllerNumber, _ := labels.Get("controller_number")
			device := "controller " + controllerNumber
			if bbuNumber, ok := labels.Get("bbu_number"); ok {
				device += " BBU " + bbuNumber
			}
			if slotNumber, ok := labels.Get("slot_number"); ok {
				device += " slot " + slotNumber
			}
			if devices[device] == nil {
				devices[device] = make(map[string]float64)
			}
			if math.IsNaN(value) {
				value = gap
			}
			devices[device][name] = value
		})
	return devices
}

// healthyHBAReadings are the readings of the controller in sasReply.
var healthyHBAReadings = map[string]float64{
	"controller_health_healthy":   1,
	"controller_health_unhealthy": 0,
	"controller_roc_temperature":  44,
}

// driveReadings are the readings of a drive in drivesReply.
var driveReadings = map[string]float64{
	"phys_drive_errors_media":               3,
	"phys_drive_errors_other":               5,
	"phys_drive_errors_predictive_failures": 7,
	"phys_drive_smart_alert_active":         1,
	"phys_drive_smart_alert_inactive":       0,
	"phys_drive_temperature":                28,
}

// megaRAIDReadings returns the readings of a MegaRAID controller with 1 for the active states and 0 for the others.
func megaRAIDReadings(active ...string) map[string]float64 {
	readings := map[string]float64{
		"controller_health_healthy":            0,
		"controller_health_unhealthy":          0,
		"controller_status_optimal":            0,
		"controller_status_degraded":           0,
		"controller_status_partially_degraded": 0,
		"controller_status_failed":             0,
		"controller_bbu_status_healthy":        0,
		"controller_bbu_status_unhealthy":      0,
		"controller_bbu_status_na":             0,
	}
	for _, metric := range active {
		readings[metric] = 1
	}
	return readings
}

type fakeStorCLI struct {
	controllers, drives             []byte
	controllersErr, drivesErr       error
	onControllerQuery, onDriveQuery func()
	controllerQueries, driveQueries int
}

func (f *fakeStorCLI) showControllers() ([]byte, error) {
	f.controllerQueries++
	if f.onControllerQuery != nil {
		f.onControllerQuery()
	}
	return f.controllers, f.controllersErr
}

func (f *fakeStorCLI) showDrives() ([]byte, error) {
	f.driveQueries++
	if f.onDriveQuery != nil {
		f.onDriveQuery()
	}
	return f.drives, f.drivesErr
}

// output returns the output of a StorCLI query with the given controller replies.
func output(replies ...string) []byte {
	return []byte(`{"Controllers":[` + strings.Join(replies, ",") + `]}`)
}

func megaRAIDReply(controllerNumber int) string {
	return fmt.Sprintf(`{
		"Command Status":{"Controller":%[1]d,"Status":"Success"},
		"Response Data":{
			"Basics":{"Controller":%[1]d,"Model":"MegaRAID 9361-8i "},
			"Version":{"Driver Name":"megaraid_sas"},
			"Status":{"BBU Status":0,"Controller Status":"Optimal"},
			"BBU_Info":[{"Model":"iBBU08","Temp":"34C"}],
			"PD LIST":[{}]
		}
	}`, controllerNumber)
}

func sasReply(controllerNumber int) string {
	return fmt.Sprintf(`{
		"Command Status":{"Controller":%[1]d,"Status":"Success"},
		"Response Data":{
			"Basics":{"Controller":%[1]d,"Model":"HBA 9400-8i"},
			"Version":{"Driver Name":"mpt3sas"},
			"Status":{"Controller Status":"OK"},
			"HwCfg":{"Temperature Sensor for ROC":"Present","ROC temperature(Degree Celsius)":44}
		}
	}`, controllerNumber)
}

func failedReply(controllerNumber int, description string) string {
	return fmt.Sprintf(`{"Command Status":{"Controller":%d,"Status":"Failure","Description":%q}}`,
		controllerNumber, description)
}

// drivesReply returns the drives with these WWNs, in slots 0, 1 and so on.
func drivesReply(controllerNumber int, wwns ...string) string {
	var sections []string
	for slot, wwn := range wwns {
		sections = append(sections, fmt.Sprintf(`
			"Drive /c%[1]d/e252/s%[2]d":[{"EID:Slt":"252:%[2]d","Med":"SSD"}],
			"Drive /c%[1]d/e252/s%[2]d - Detailed Information":{
				"Drive /c%[1]d/e252/s%[2]d State":{
					"Media Error Count":3,
					"Other Error Count":5,
					"Drive Temperature":" 28C (82.40 F)",
					"Predictive Failure Count":7,
					"S.M.A.R.T alert flagged by drive":"Yes"
				},
				"Drive /c%[1]d/e252/s%[2]d Device attributes":{"WWN":%[3]q}
			}`, controllerNumber, slot, wwn))
	}
	return fmt.Sprintf(`{"Command Status":{"Controller":%d,"Status":"Success"},"Response Data":{%s}}`,
		controllerNumber, strings.Join(sections, ","))
}
