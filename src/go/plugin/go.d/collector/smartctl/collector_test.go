// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataTypeSataScan, _         = os.ReadFile("testdata/type-sat/scan.json")
	dataTypeSataDeviceHDDSda, _ = os.ReadFile("testdata/type-sat/device-hdd-sda.json")
	dataTypeSataDeviceSSDSdc, _ = os.ReadFile("testdata/type-sat/device-ssd-sdc.json")

	dataTypeNvmeScan, _        = os.ReadFile("testdata/type-nvme/scan.json")
	dataTypeNvmeDeviceNvme0, _ = os.ReadFile("testdata/type-nvme/device-nvme0.json")
	dataTypeNvmeDeviceNvme1, _ = os.ReadFile("testdata/type-nvme/device-nvme1.json")

	dataTypeScsiScan, _      = os.ReadFile("testdata/type-scsi/scan.json")
	dataTypeScsiDeviceSda, _ = os.ReadFile("testdata/type-scsi/device-sda.json")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,

		"dataTypeSataScan":         dataTypeSataScan,
		"dataTypeSataDeviceHDDSda": dataTypeSataDeviceHDDSda,
		"dataTypeSataDeviceSSDSdc": dataTypeSataDeviceSSDSdc,

		"dataTypeNvmeScan":        dataTypeNvmeScan,
		"dataTypeNvmeDeviceNvme0": dataTypeNvmeDeviceNvme0,
		"dataTypeNvmeDeviceNvme1": dataTypeNvmeDeviceNvme1,

		"dataTypeScsiScan":      dataTypeScsiScan,
		"dataTypeScsiDeviceSda": dataTypeScsiDeviceSda,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		prepare  func(t *testing.T)
		wantFail bool
	}{
		"fails if invalid power mode": {
			wantFail: true,
			config: func() Config {
				cfg := New().Config
				cfg.NoCheckPowerMode = "invalid"
				return cfg
			}(),
		},
		"success with default config": {
			wantFail: false,
			config:   New().Config,
			// Init on Windows resolves the smartctl binary; elsewhere smartctl runs through ndsudo.
			prepare: func(t *testing.T) { collecttest.InstallFakeExecutable(t, "smartctl") },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if test.prepare != nil {
				test.prepare(t)
			}
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
}

func TestCollector_initDirectSmartctlCli(t *testing.T) {
	tests := map[string]struct {
		prepare  func(t *testing.T) (wantPath string)
		wantFail bool
	}{
		"found in PATH": {
			prepare: func(t *testing.T) string { return collecttest.InstallFakeExecutable(t, "smartctl") },
		},
		"found in the smartmontools install directory": {
			prepare: func(t *testing.T) string {
				t.Setenv("PATH", t.TempDir())
				programFiles := t.TempDir()
				t.Setenv("ProgramFiles", programFiles)
				path := filepath.Join(programFiles, "smartmontools", "bin", "smartctl.exe")
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, nil, 0o755))
				return path
			},
		},
		"fails if smartctl is not installed": {
			wantFail: true,
			prepare: func(t *testing.T) string {
				t.Setenv("PATH", t.TempDir())
				t.Setenv("ProgramFiles", t.TempDir())
				return ""
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			wantPath := test.prepare(t)

			cli, err := New().initDirectSmartctlCli()

			if test.wantFail {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.IsType(t, &directSmartctlCli{}, cli)
			assert.Equal(t, wantPath, cli.(*directSmartctlCli).smartctlPath)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	tests := map[string]struct {
		prepare func() *Collector
	}{
		"not initialized exec": {
			prepare: func() *Collector {
				return New()
			},
		},
		"after check": {
			prepare: func() *Collector {
				collr := New()
				collr.exec = prepareMockOkTypeSata()
				_ = collr.Check(context.Background())
				return collr
			},
		},
		"after collect": {
			prepare: func() *Collector {
				collr := New()
				collr.exec = prepareMockOkTypeSata()
				newTestJob(t, collr).collect(t)
				return collr
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := test.prepare()

			assert.NotPanics(t, func() { collr.Cleanup(context.Background()) })
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		prepareMock func() *mockSmartctlCliExec
		wantFail    bool
	}{
		"success type sata devices": {
			wantFail:    false,
			prepareMock: prepareMockOkTypeSata,
		},
		"success type nvme devices": {
			wantFail:    false,
			prepareMock: prepareMockOkTypeNvme,
		},
		"error on scan": {
			wantFail:    true,
			prepareMock: prepareMockErrOnScan,
		},
		"unexpected response on scan": {
			wantFail:    true,
			prepareMock: prepareMockUnexpectedResponse,
		},
		"empty response on scan": {
			wantFail:    true,
			prepareMock: prepareMockEmptyResponse,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			mock := test.prepareMock()
			collr.exec = mock

			if test.wantFail {
				assert.Error(t, collr.Check(context.Background()))
			} else {
				assert.NoError(t, collr.Check(context.Background()))
			}
		})
	}
}

func TestCollector_CollectDeviceNameWithWhitespace(t *testing.T) {
	const deviceName = "IOService:/Example Controller(Example)@0/Namespace@1"

	collr := New()
	collr.exec = &mockSmartctlCliExec{
		scanData: nvmeScanData(t, deviceName),
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, deviceName, name)
			require.Equal(t, "nvme", deviceType)
			return replaceFixtureValue(t, dataTypeNvmeDeviceNvme0, "/dev/nvme0", deviceName), nil
		},
	}

	out := newTestJob(t, collr).collect(t)
	require.Len(t, out.created, 4)
	require.Len(t, out.values, 5)
	for _, chart := range out.created {
		assert.Equal(t, -1, strings.IndexFunc(chart.ChartID, unicode.IsSpace), chart.ChartID)
		assert.Equal(t, deviceName, chart.Labels["device_name"])
	}
}

func TestCollector_NormalizedDeviceIdentityDoesNotAlias(t *testing.T) {
	const (
		whitespaceName = "IOService:/Example Controller(Example)@0/Namespace@1"
		underscoreName = "IOService:/Example_Controller(Example)@0/Namespace@1"
	)

	collectIDs := func(t *testing.T, concurrentScans int) map[string]string {
		collr := New()
		collr.ConcurrentScans = concurrentScans
		collr.exec = &mockSmartctlCliExec{
			scanData: nvmeScanData(t, whitespaceName, underscoreName),
			deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
				require.Equal(t, "nvme", deviceType)
				return replaceFixtureValue(t, dataTypeNvmeDeviceNvme0, "/dev/nvme0", name), nil
			},
		}

		out := newTestJob(t, collr).collect(t)
		require.Len(t, out.created, 8)
		require.Len(t, out.values, 10)
		ids := make(map[string]string)
		for _, chart := range out.created {
			if chart.Meta.Context == "smartctl.device_power_on_time" {
				ids[chart.Labels["device_name"]] = chart.ChartID
			}
		}
		require.Len(t, ids, 2)
		require.NotEqual(t, ids[whitespaceName], ids[underscoreName])
		return ids
	}

	sequential := collectIDs(t, 0)
	concurrent := collectIDs(t, 2)
	assert.Equal(t, sequential, concurrent)
}

func TestCollector_UnchangedRescanDoesNotForceDevicePoll(t *testing.T) {
	const deviceName = "/dev/nvme0"

	scans := 0
	devicePolls := 0
	collr := New()
	clock := setManualClock(collr)
	collr.ScanEvery = confopt.Duration(time.Minute)
	collr.PollDevicesEvery = confopt.Duration(time.Hour)
	collr.exec = &mockSmartctlCliExec{
		scanDataFunc: func() ([]byte, error) {
			scans++
			return nvmeScanData(t, deviceName), nil
		},
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, deviceName, name)
			require.Equal(t, "nvme", deviceType)
			devicePolls++
			return dataTypeNvmeDeviceNvme0, nil
		},
	}

	job := newTestJob(t, collr)
	first := job.collect(t)
	require.NotEmpty(t, first.values)
	clock.advance(2 * time.Minute)
	second := job.collect(t)
	require.Equal(t, first.values, second.values)
	assert.Empty(t, second.created)
	assert.Empty(t, second.removed)
	assert.Equal(t, 2, scans)
	assert.Equal(t, 1, devicePolls)
}

func TestCollector_AddedDeviceForcesDevicePoll(t *testing.T) {
	scans := [][]byte{
		nvmeScanData(t, "/dev/nvme0"),
		nvmeScanData(t, "/dev/nvme0", "/dev/nvme1"),
	}
	scanIndex := 0
	devicePolls := make(map[string]int)
	collr := New()
	clock := setManualClock(collr)
	collr.ScanEvery = confopt.Duration(time.Minute)
	collr.PollDevicesEvery = confopt.Duration(time.Hour)
	collr.exec = &mockSmartctlCliExec{
		scanDataFunc: func() ([]byte, error) {
			idx := min(scanIndex, len(scans)-1)
			scanIndex++
			return scans[idx], nil
		},
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, "nvme", deviceType)
			devicePolls[name]++
			switch name {
			case "/dev/nvme0":
				return dataTypeNvmeDeviceNvme0, nil
			case "/dev/nvme1":
				return dataTypeNvmeDeviceNvme1, nil
			default:
				return nil, fmt.Errorf("unexpected device %q", name)
			}
		},
	}

	job := newTestJob(t, collr)
	first := job.collect(t)
	require.Len(t, first.values, 5)
	clock.advance(2 * time.Minute)
	second := job.collect(t)
	require.Len(t, second.values, 10)
	assert.Equal(t, map[string]int{"/dev/nvme0": 2, "/dev/nvme1": 1}, devicePolls)
}

func TestCollector_RemovesChartsUsingAttachedResponseIdentity(t *testing.T) {
	const (
		scanName     = "IOService:/ScanAlias@0/Namespace@1"
		responseName = "IOService:/Example Controller(Example)@0/Namespace@1"
	)

	scans := [][]byte{
		nvmeScanData(t, scanName),
		nvmeScanData(t),
		nvmeScanData(t, scanName),
	}
	scanIndex := 0
	collr := New()
	clock := setManualClock(collr)
	collr.ScanEvery = confopt.Duration(time.Minute)
	collr.PollDevicesEvery = confopt.Duration(time.Hour)
	collr.exec = &mockSmartctlCliExec{
		scanDataFunc: func() ([]byte, error) {
			idx := min(scanIndex, len(scans)-1)
			scanIndex++
			return scans[idx], nil
		},
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, scanName, name)
			require.Equal(t, "nvme", deviceType)
			return replaceFixtureValue(t, dataTypeNvmeDeviceNvme0, "/dev/nvme0", responseName), nil
		},
	}

	job := newTestJob(t, collr)
	first := job.collect(t)
	require.Len(t, first.created, 4)
	require.Len(t, first.values, 5)

	clock.advance(2 * time.Minute)
	second := job.collect(t)
	require.Empty(t, second.values)
	assert.ElementsMatch(t, slices.Collect(maps.Keys(first.created)), second.removed)
	assert.Empty(t, collr.ChartTemplateSet().Entries())

	// Once removal has been published, an empty cache must trigger backoff.
	clock.advance(10 * time.Second)
	_, err := job.cycle(t)
	require.ErrorContains(t, err, "no metrics collected")
	clock.advance(2 * time.Minute)
	recovered := job.collect(t)
	assert.Len(t, recovered.created, len(first.created))
	assert.Equal(t, first.values, recovered.values)
}

func TestCollector_EmitsOnlyChartBackedAttributeMetrics(t *testing.T) {
	c := New()
	c.exec = &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return dataTypeSataDeviceHDDSda, nil },
	}
	out := newTestJob(t, c).collect(t)
	require.Len(t, out.created, 39)
	scalars := 0
	c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()).ForEachSeries(func(_ string, _ metrix.LabelView, _ float64) { scalars++ })
	assert.Len(t, out.values, scalars)
	for _, chart := range out.created {
		assert.NotContains(t, chart.Meta.Context, "unknown_attribute")
		assert.False(t, strings.HasSuffix(chart.Meta.Context, "_raw"))
	}
}

func TestCollector_RetriesUnresolvedScsiTypeThroughForcedScan(t *testing.T) {
	const deviceName = "/dev/sda"

	satCalls := 0
	scsiCalls := 0
	collr := New()
	collr.ScanEvery = 0
	collr.PollDevicesEvery = confopt.Duration(time.Hour)
	collr.exec = &mockSmartctlCliExec{
		scanData: deviceScanData(t, "scsi", "SCSI", deviceName),
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, deviceName, name)
			switch deviceType {
			case "sat":
				satCalls++
				if satCalls == 1 {
					return nil, fmt.Errorf("transient SAT probe failure")
				}
				return dataTypeSataDeviceHDDSda, nil
			case "scsi":
				scsiCalls++
				return []byte(`{"smartctl":{"exit_status":2,"messages":[{"string":"open failed: No such device"}]}}`), fmt.Errorf("exit status 2")
			default:
				return nil, fmt.Errorf("unexpected device type %q", deviceType)
			}
		},
	}

	job := newTestJob(t, collr)
	_, err := job.cycle(t)
	require.ErrorContains(t, err, "no metrics collected")
	assert.True(t, collr.forceScan)
	require.Contains(t, collr.scannedDevices, deviceName+"|scsi")
	assert.True(t, collr.scannedDevices[deviceName+"|scsi"].typeUnresolved)

	out := job.collect(t)
	require.NotEmpty(t, out.values)
	assert.Equal(t, 3, satCalls)
	assert.Equal(t, 1, scsiCalls)
	assert.Contains(t, collr.scannedDevices, deviceName+"|sat")
	assert.NotContains(t, collr.scannedDevices, deviceName+"|scsi")
	collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
}

func TestCollector_RetriesUnresolvedScsiTypeWithScanEveryDisabled(t *testing.T) {
	const deviceName = "/dev/sda"

	for name, firstProbe := range map[string]func() ([]byte, error){
		"transport failure": func() ([]byte, error) {
			return nil, fmt.Errorf("transient SAT probe failure")
		},
		"device open failure": func() ([]byte, error) {
			data := bytes.Replace(dataTypeSataDeviceHDDSda, []byte(`"exit_status": 0`), []byte(`"exit_status": 2`), 1)
			return data, fmt.Errorf("exit status 2")
		},
		"ATA command failure": func() ([]byte, error) {
			data := bytes.Replace(dataTypeSataDeviceHDDSda, []byte(`"exit_status": 0`), []byte(`"exit_status": 4`), 1)
			return data, fmt.Errorf("exit status 4")
		},
	} {
		t.Run(name, func(t *testing.T) {
			satProbes := 0
			collr := New()
			collr.ScanEvery = 0
			collr.exec = &mockSmartctlCliExec{
				scanData: deviceScanData(t, "scsi", "SCSI", deviceName),
				deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
					require.Equal(t, deviceName, name)
					require.Equal(t, "sat", deviceType)
					satProbes++
					if satProbes == 1 {
						return firstProbe()
					}
					return dataTypeSataDeviceHDDSda, nil
				},
			}

			first, err := collr.scanDevices()
			require.NoError(t, err)
			require.Contains(t, first, deviceName+"|scsi")
			assert.True(t, first[deviceName+"|scsi"].typeUnresolved)
			collr.scannedDevices = first

			second, err := collr.scanDevices()
			require.NoError(t, err)
			require.Contains(t, second, deviceName+"|sat")
			assert.Equal(t, 2, satProbes)
			collr.scannedDevices = second

			third, err := collr.scanDevices()
			require.NoError(t, err)
			require.Contains(t, third, deviceName+"|sat")
			assert.Equal(t, 2, satProbes, "confirmed SAT devices must use the cached fast path")
		})
	}
}

func TestCollector_RemovesOnlyChartsOwnedByDisappearedDevice(t *testing.T) {
	const (
		firstScanName  = "/dev/alias0"
		secondScanName = "/dev/alias1"
		firstName      = "foo"
		secondName     = "foo_type_nvme_bar"
	)

	scans := [][]byte{
		nvmeScanData(t, firstScanName, secondScanName),
		nvmeScanData(t, secondScanName),
	}
	scanIndex := 0
	collr := New()
	clock := setManualClock(collr)
	collr.ScanEvery = confopt.Duration(time.Minute)
	collr.PollDevicesEvery = confopt.Duration(time.Minute)
	collr.exec = &mockSmartctlCliExec{
		scanDataFunc: func() ([]byte, error) {
			idx := min(scanIndex, len(scans)-1)
			scanIndex++
			return scans[idx], nil
		},
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, "nvme", deviceType)
			switch name {
			case firstScanName:
				return replaceFixtureValue(t, dataTypeNvmeDeviceNvme0, "/dev/nvme0", firstName), nil
			case secondScanName:
				return replaceFixtureValue(t, dataTypeNvmeDeviceNvme0, "/dev/nvme0", secondName), nil
			default:
				return nil, fmt.Errorf("unexpected device %q", name)
			}
		},
	}

	job := newTestJob(t, collr)
	first := job.collect(t)
	require.Len(t, first.created, 8)
	require.Len(t, first.values, 10)

	clock.advance(2 * time.Minute)
	second := job.collect(t)
	require.Len(t, second.values, 5)

	var removed []string
	for id, chart := range first.created {
		if chart.Labels["device_name"] == firstName {
			removed = append(removed, id)
		} else {
			assert.Equal(t, secondName, chart.Labels["device_name"])
		}
	}
	require.Len(t, removed, 4)
	assert.ElementsMatch(t, removed, second.removed)
	assert.Empty(t, second.created)
}

func TestCollector_ReplacesChangedResponseIdentity(t *testing.T) {
	const (
		scanName   = "IOService:/ScanAlias@0/Namespace@1"
		firstName  = "IOService:/First Controller(Example)@0/Namespace@1"
		secondName = "IOService:/Second Controller(Example)@0/Namespace@1"
	)

	responses := []string{firstName, secondName}
	responseIndex := 0
	collr := New()
	clock := setManualClock(collr)
	collr.PollDevicesEvery = confopt.Duration(time.Minute)
	collr.exec = &mockSmartctlCliExec{
		scanData: nvmeScanData(t, scanName),
		deviceDataFunc: func(name, deviceType, _ string) ([]byte, error) {
			require.Equal(t, scanName, name)
			require.Equal(t, "nvme", deviceType)
			idx := min(responseIndex, len(responses)-1)
			responseIndex++
			return replaceFixtureValue(t, dataTypeNvmeDeviceNvme0, "/dev/nvme0", responses[idx]), nil
		},
	}

	job := newTestJob(t, collr)
	first := job.collect(t)
	require.Len(t, first.values, 5)
	require.Len(t, first.created, 4)

	clock.advance(2 * time.Minute)
	second := job.collect(t)
	require.Len(t, second.values, 5)
	require.Len(t, second.created, 4)
	for _, chart := range first.created {
		assert.Equal(t, firstName, chart.Labels["device_name"])
	}
	for _, chart := range second.created {
		assert.Equal(t, secondName, chart.Labels["device_name"])
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(first.created)), second.removed)
}

func TestCollector_AttachmentCollisionDoesNotRecordOrphanState(t *testing.T) {
	for _, concurrentScans := range []int{0, 2} {
		t.Run(fmt.Sprintf("concurrent_scans=%d", concurrentScans), func(t *testing.T) {
			collr := New()
			collr.ConcurrentScans = concurrentScans
			collr.exec = &mockSmartctlCliExec{
				scanData: nvmeScanData(t, "/dev/alias0", "/dev/alias1"),
				deviceDataFunc: func(_, deviceType, _ string) ([]byte, error) {
					require.Equal(t, "nvme", deviceType)
					return dataTypeNvmeDeviceNvme0, nil
				},
			}

			out := newTestJob(t, collr).collect(t)
			require.Len(t, out.created, 4)
			require.Len(t, out.values, 5)
			assert.Len(t, collr.ChartTemplateSet().Entries(), 1)
			collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_DisambiguatesConflictingAttributeNames(t *testing.T) {
	data := replaceFixtureValue(t, dataTypeSataDeviceHDDSda, "Raw_Read_Error_Rate", "Duplicate Name")
	data = replaceFixtureValue(t, data, "Throughput_Performance", "Duplicate/Name")

	for name, response := range map[string][]byte{
		"original order": data,
		"reverse order":  reverseSmartAttributes(t, data),
	} {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.exec = &mockSmartctlCliExec{
				scanData: deviceScanData(t, "sat", "ATA", "/dev/sda"),
				deviceDataFunc: func(deviceName, deviceType, _ string) ([]byte, error) {
					require.Equal(t, "/dev/sda", deviceName)
					require.Equal(t, "sat", deviceType)
					return response, nil
				},
			}

			out := newTestJob(t, collr).collect(t)
			require.Len(t, out.created, 39)
			collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
			for key, want := range map[string]int64{
				"device_sda_type_sat_smart_attr_duplicate_name_id_1_normalized/duplicate_name_id_1": 100,
				"device_sda_type_sat_smart_attr_duplicate_name_id_1/duplicate_name_id_1":            0,
				"device_sda_type_sat_smart_attr_duplicate_name_id_2_normalized/duplicate_name_id_2": 148,
				"device_sda_type_sat_smart_attr_duplicate_name_id_2/duplicate_name_id_2":            48,
			} {
				require.Contains(t, out.values, key)
				assert.Equal(t, want, out.values[key])
			}
			assert.NotContains(t, out.created, "device_sda_type_sat_smart_attr_duplicate_name_normalized")
			assert.Contains(t, out.created, "device_sda_type_sat_smart_attr_spin_up_time")
		})
	}
}

func TestCollector_KeepsConflictingAttributeIdentityAcrossPolls(t *testing.T) {
	firstResponse := replaceFixtureValue(t, dataTypeSataDeviceHDDSda, "Raw_Read_Error_Rate", "Duplicate Name")
	firstResponse = replaceFixtureValue(t, firstResponse, "Throughput_Performance", "Duplicate/Name")
	secondResponse := replaceFixtureValue(t, firstResponse, "Duplicate/Name", "Throughput_Performance")
	responses := [][]byte{firstResponse, secondResponse}
	responseIndex := 0

	collr := New()
	clock := setManualClock(collr)
	collr.PollDevicesEvery = confopt.Duration(time.Minute)
	collr.exec = &mockSmartctlCliExec{
		scanData: deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(deviceName, deviceType, _ string) ([]byte, error) {
			require.Equal(t, "/dev/sda", deviceName)
			require.Equal(t, "sat", deviceType)
			idx := min(responseIndex, len(responses)-1)
			responseIndex++
			return responses[idx], nil
		},
	}

	job := newTestJob(t, collr)
	first := job.collect(t)
	require.NotEmpty(t, first.values)
	clock.advance(2 * time.Minute)
	second := job.collect(t)
	require.Equal(t, 2, responseIndex)
	assert.Equal(t, first.values, second.values)
	assert.Empty(t, second.created)
	assert.Empty(t, second.removed)
	assert.Contains(t, second.values, "device_sda_type_sat_smart_attr_duplicate_name_id_1_normalized/duplicate_name_id_1")
	assert.Contains(t, second.values, "device_sda_type_sat_smart_attr_duplicate_name_id_2_normalized/duplicate_name_id_2")
}

func TestCollector_AttachmentIsAtomic(t *testing.T) {
	// A decoded name that collides with another normalized chart invalidates
	// this attachment only. The next valid poll can attach the device.
	bad := replaceFixtureValue(t, dataTypeSataDeviceHDDSda, "Throughput_Performance", "Raw_Read_Error_Rate_normalized")
	c := New()
	clock := setManualClock(c)
	mock := prepareMockOkTypeSata()
	read := mock.deviceDataFunc
	mock.deviceDataFunc = func(name, typ, mode string) ([]byte, error) {
		if name == "/dev/sda" {
			return bad, nil
		}
		return read(name, typ, mode)
	}
	c.exec = mock
	job := newTestJob(t, c)
	first := job.collect(t)
	require.NotEmpty(t, first.created)
	for _, chart := range first.created {
		assert.Equal(t, "sdc", chart.Labels["device_name"])
	}
	require.Len(t, c.ChartTemplateSet().Entries(), 1)
	mock.deviceDataFunc = read
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	next := job.collect(t)
	assert.Len(t, next.created, 39)
	assert.Empty(t, next.removed)
	assert.Len(t, c.ChartTemplateSet().Entries(), 2)
}

func TestCollector_AttributeMetricIdentityMatchesChart(t *testing.T) {
	data := replaceFixtureValue(t, dataTypeSataDeviceHDDSda, "Power_On_Hours", "Power/On_Hours")
	c := New()
	c.exec = &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return data, nil },
	}
	out := newTestJob(t, c).collect(t)
	assert.Contains(t, out.values, "device_sda_type_sat_smart_attr_power_on_hours/power_on_hours")
}

func nvmeScanData(t *testing.T, deviceNames ...string) []byte {
	return deviceScanData(t, "nvme", "NVMe", deviceNames...)
}

func deviceScanData(t *testing.T, deviceType, protocol string, deviceNames ...string) []byte {
	t.Helper()

	devices := make([]map[string]string, 0, len(deviceNames))
	for _, name := range deviceNames {
		devices = append(devices, map[string]string{
			"name":      name,
			"info_name": name,
			"type":      deviceType,
			"protocol":  protocol,
		})
	}
	data, err := json.Marshal(map[string]any{"devices": devices})
	require.NoError(t, err)
	return data
}

func replaceFixtureValue(t *testing.T, data []byte, old, new string) []byte {
	t.Helper()
	require.Positive(t, bytes.Count(data, []byte(old)), "fixture does not contain %q", old)
	return bytes.ReplaceAll(data, []byte(old), []byte(new))
}

func reverseSmartAttributes(t *testing.T, data []byte) []byte {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal(data, &payload))
	attrs := payload["ata_smart_attributes"].(map[string]any)["table"].([]any)
	for left, right := 0, len(attrs)-1; left < right; left, right = left+1, right-1 {
		attrs[left], attrs[right] = attrs[right], attrs[left]
	}
	result, err := json.Marshal(payload)
	require.NoError(t, err)
	return result
}

func prepareMockOkTypeSata() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		errOnScan: false,
		scanData:  dataTypeSataScan,
		deviceDataFunc: func(deviceName, deviceType, powerMode string) ([]byte, error) {
			if deviceType != "sat" {
				return nil, fmt.Errorf("unexpected device type %s", deviceType)
			}
			switch deviceName {
			case "/dev/sda":
				return dataTypeSataDeviceHDDSda, nil
			case "/dev/sdc":
				return dataTypeSataDeviceSSDSdc, nil
			default:
				return nil, fmt.Errorf("unexpected device name %s", deviceName)
			}
		},
	}
}

func prepareMockOkTypeNvme() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		errOnScan: false,
		scanData:  dataTypeNvmeScan,
		deviceDataFunc: func(deviceName, deviceType, powerMode string) ([]byte, error) {
			if deviceType != "nvme" {
				return nil, fmt.Errorf("unexpected device type %s", deviceType)
			}
			switch deviceName {
			case "/dev/nvme0":
				return dataTypeNvmeDeviceNvme0, nil
			case "/dev/nvme1":
				return dataTypeNvmeDeviceNvme1, nil
			default:
				return nil, fmt.Errorf("unexpected device name %s", deviceName)
			}
		},
	}
}

func prepareMockOkTypeScsi() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		errOnScan: false,
		scanData:  dataTypeScsiScan,
		deviceDataFunc: func(deviceName, deviceType, powerMode string) ([]byte, error) {
			if deviceType != "scsi" {
				return nil, fmt.Errorf("unexpected device type %s", deviceType)
			}
			switch deviceName {
			case "/dev/sda":
				return dataTypeScsiDeviceSda, nil
			default:
				return nil, fmt.Errorf("unexpected device name %s", deviceName)
			}
		},
	}
}

func prepareMockOkTypeSataNonFatalExitStatus() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		errOnScan: false,
		scanData:  dataTypeSataScan,
		deviceDataFunc: func(deviceName, deviceType, powerMode string) ([]byte, error) {
			if deviceType != "sat" {
				return nil, fmt.Errorf("unexpected device type %s", deviceType)
			}
			// Simulate smartctl exit status 32 (bit 5): some attributes were <= threshold in the past.
			// The data is still valid and should be processed.
			var data []byte
			switch deviceName {
			case "/dev/sda":
				data = bytes.Replace(dataTypeSataDeviceHDDSda, []byte(`"exit_status": 0`), []byte(`"exit_status": 32`), 1)
			case "/dev/sdc":
				data = bytes.Replace(dataTypeSataDeviceSSDSdc, []byte(`"exit_status": 0`), []byte(`"exit_status": 32`), 1)
			default:
				return nil, fmt.Errorf("unexpected device name %s", deviceName)
			}

			// Verify that the modified payload actually encodes smartctl.exit_status == 32.
			v := gjson.GetBytes(data, "smartctl.exit_status")
			if !v.Exists() || v.Int() != 32 {
				panic("prepareMockOkTypeSataNonFatalExitStatus: failed to construct payload with smartctl.exit_status == 32")
			}
			return data, fmt.Errorf("exit status 32")
		},
	}
}

func prepareMockErrOnScan() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		errOnScan: true,
	}
}

func prepareMockUnexpectedResponse() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		scanData:       []byte(randomJsonData),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return []byte(randomJsonData), nil },
	}
}

func prepareMockEmptyResponse() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{}
}

// manualClock drives the scan and device-poll schedules without depending on the wall clock, whose readings do
// not advance between back-to-back calls on Windows.
type manualClock struct {
	now time.Time
}

func setManualClock(collr *Collector) *manualClock {
	clock := &manualClock{
		now: time.Unix(1700000000, 0),
	}
	collr.now = func() time.Time { return clock.now }
	return clock
}

func (c *manualClock) advance(d time.Duration) {
	c.now = c.now.Add(d)
}

type mockSmartctlCliExec struct {
	errOnScan      bool
	scanData       []byte
	scanDataFunc   func() ([]byte, error)
	deviceDataFunc func(deviceName, deviceType, powerMode string) ([]byte, error)
}

func (m *mockSmartctlCliExec) scan(_ bool) (*gjson.Result, error) {
	if m.scanDataFunc != nil {
		data, err := m.scanDataFunc()
		if err != nil {
			return nil, err
		}
		res := gjson.ParseBytes(data)
		return &res, nil
	}
	if m.errOnScan {
		return nil, fmt.Errorf("mock.scan() error")
	}
	res := gjson.ParseBytes(m.scanData)
	return &res, nil
}

func (m *mockSmartctlCliExec) probeSAT(deviceName, powerMode string) (*gjson.Result, error) {
	return m.deviceInfo(deviceName, "sat", powerMode)
}

func (m *mockSmartctlCliExec) deviceInfo(deviceName, deviceType, powerMode string) (*gjson.Result, error) {
	if m.deviceDataFunc == nil {
		return nil, nil
	}
	bs, err := m.deviceDataFunc(deviceName, deviceType, powerMode)
	if len(bs) == 0 {
		return nil, err
	}
	res := gjson.ParseBytes(bs)
	return &res, err
}

var randomJsonData = `
{
    "elephant": {
        "burn": false,
        "mountain": true,
        "fog": false,
        "skin": -1561907625,
        "burst": "anyway",
        "shadow": 1558616893
    },
    "start": "ever",
    "base": 2093056027,
    "mission": -2007590351,
    "victory": 999053756,
    "die": false
}
`
