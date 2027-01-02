// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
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
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/smartctlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// The chart snapshot pins what the dashboard shows: chart IDs, titles, families,
// priorities, units, dimension algorithms and values. smartctl builds its
// charts in Go, so no charts.yaml diff shows these changes. After an intended
// chart change, regenerate the snapshot and review its diff:
//
//	go test ./plugin/go.d/collector/smartctl/ -run TestCollector_ChartSnapshot -update-chart-snapshot
var updateChartSnapshot = flag.Bool("update-chart-snapshot", false, "rewrite "+chartSnapshotFile)

const (
	chartSnapshotFile   = "testdata/chart-snapshot.tsv"
	chartSnapshotHeader = "fixture\tchart\tcontext\tfamily\ttitle\ttype\tunits\tpriority\torder\tdimension\talgorithm\tmultiplier\tdivisor\thidden\tfloat\tvalue"
)

func TestCollector_ChartSnapshot(t *testing.T) {
	want, err := readChartSnapshot()
	if !*updateChartSnapshot {
		require.NoError(t, err)
	}
	sata := map[string][]byte{"sda": dataTypeSataDeviceHDDSda, "sdc": dataTypeSataDeviceSSDSdc}
	nvme := map[string][]byte{"nvme0": dataTypeNvmeDeviceNvme0, "nvme1": dataTypeNvmeDeviceNvme1}
	scsi := map[string][]byte{"sda": dataTypeScsiDeviceSda}
	ssd := map[string][]byte{"sda": []byte(ataSSD), "sdb": []byte(sasSSD)}
	tests := map[string]struct {
		fixture    string
		mock       func() *mockSmartctlCliExec
		concurrent int
		devices    map[string][]byte
	}{
		"sata":                   {"sata", prepareMockOkTypeSata, 0, sata},
		"concurrent sata":        {"sata", prepareMockOkTypeSata, 2, sata},
		"nonfatal exit":          {"sata", prepareMockOkTypeSataNonFatalExitStatus, 0, sata},
		"nvme with extra device": {"nvme", prepareMockOkTypeNvme, 0, nvme},
		"scsi":                   {"scsi", prepareMockOkTypeScsi, 0, scsi},
		"ata and sas endurance":  {"ssd", prepareMockSSD, 2, ssd},
	}
	got := make(map[string][]string)

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.exec = test.mock()
			collr.ConcurrentScans = test.concurrent
			switch test.fixture {
			case "nvme":
				collr.ExtraDevices = []ConfigExtraDevice{{Name: "/dev/nvme1", Type: "nvme"}}
			case "ssd":
				collr.NoCheckPowerMode = "never"
			}
			clock := setManualClock(collr)
			job := newTestJob(t, collr)
			first := job.collect(t)
			rows := first.snapshotRows(t, test.fixture)
			if !*updateChartSnapshot {
				assert.Equal(t, want[test.fixture], rows)
			} else if prev, ok := got[test.fixture]; ok {
				require.Equal(t, prev, rows, "cases sharing a fixture must publish the same charts")
			}
			got[test.fixture] = rows
			for _, chart := range first.created {
				name, _, ok := strings.Cut(strings.TrimPrefix(chart.ChartID, "device_"), "_type_")
				require.True(t, ok, chart.ChartID)
				raw, ok := test.devices[name]
				require.True(t, ok, name)
				resp := gjson.ParseBytes(raw)
				model := resp.Get("model_name").String()
				if model == "" {
					model = resp.Get("scsi_model_name").String()
				}
				if model == "" {
					model = "unknown"
				}
				assert.Equal(t, map[string]string{
					"device_name":   strings.TrimPrefix(resp.Get("device.name").String(), "/dev/"),
					"device_type":   resp.Get("device.type").String(),
					"model_name":    model,
					"serial_number": resp.Get("serial_number").String(),
				}, chart.Labels, chart.ChartID)
			}
			collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
			initial := collr.ChartTemplateSet()
			clock.advance(collr.ScanEvery.Duration() + time.Second)
			next := job.collect(t)
			assert.Same(t, initial, collr.ChartTemplateSet())
			assert.Empty(t, next.created)
			assert.Empty(t, next.removed)
			assert.Equal(t, first.values, next.values)
		})
	}

	// The snapshot holds exactly the table's fixtures. An update keeps the stored
	// rows of fixtures that a filtered run skipped.
	fixtures := make(map[string][]string)
	for _, test := range tests {
		fixtures[test.fixture] = want[test.fixture]
	}
	if !*updateChartSnapshot {
		assert.ElementsMatch(t, slices.Collect(maps.Keys(fixtures)), slices.Collect(maps.Keys(want)), "fixtures in %s", chartSnapshotFile)
		return
	}
	if t.Failed() {
		return // a failing run must not rewrite the snapshot
	}
	maps.Copy(fixtures, got)
	writeChartSnapshot(t, fixtures)
}

func readChartSnapshot() (map[string][]string, error) {
	data, err := os.ReadFile(chartSnapshotFile)
	if err != nil {
		return nil, err
	}
	header, body, _ := strings.Cut(string(data), "\n")
	if header != chartSnapshotHeader {
		return nil, errors.New("unexpected snapshot header: " + header)
	}
	rows := make(map[string][]string)
	for row := range strings.SplitSeq(strings.TrimSpace(body), "\n") {
		fixture, _, _ := strings.Cut(row, "\t")
		rows[fixture] = append(rows[fixture], row)
	}
	return rows, nil
}

func writeChartSnapshot(t *testing.T, rows map[string][]string) {
	t.Helper()
	var b strings.Builder
	b.WriteString(chartSnapshotHeader + "\n")
	for _, fixture := range slices.Sorted(maps.Keys(rows)) {
		for _, row := range rows[fixture] {
			b.WriteString(row + "\n")
		}
	}
	require.NoError(t, os.WriteFile(chartSnapshotFile, []byte(b.String()), 0o644))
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

func TestCollector_SCSIBehindController(t *testing.T) {
	for _, concurrent := range []int{0, 2} {
		t.Run(fmt.Sprintf("concurrent_scans=%d", concurrent), func(t *testing.T) {
			collr := New()
			collr.ConcurrentScans = concurrent
			collr.ExtraDevices = []ConfigExtraDevice{
				{Name: "/dev/sda", Type: "cciss,0"},
				{Name: "/dev/sda", Type: "cciss,1"},
			}
			collr.exec = &mockSmartctlCliExec{
				scanData: []byte(`{"devices":[]}`),
				deviceDataFunc: func(_, typ, _ string) ([]byte, error) {
					// smartctl omits the slot number from the reported device type.
					n := 1
					if typ == "cciss,1" {
						n = 2
					}
					return fmt.Appendf(nil, `{
						"device":{"name":"/dev/sda","type":"cciss","protocol":"SCSI"},
						"scsi_error_counter_log":{
							"read":{"total_uncorrected_errors":%d},
							"write":{"total_errors_corrected":3},
							"verify":{"total_uncorrected_errors":4}
						}
					}`, n), nil
				},
			}

			clock := setManualClock(collr)
			job := newTestJob(t, collr)
			first := job.collect(t)
			require.Len(t, first.created, 6)
			for i, disk := range collr.ExtraDevices {
				prefix := "device_sda_type_" + disk.Type + "_"
				for _, op := range []string{"read", "write", "verify"} {
					chart := first.created[prefix+op+"_errors_rate"]
					assert.Equal(t, disk.Type, chart.Labels["device_type"])
				}
				assert.Equal(t, int64(i+1), first.values[prefix+"read_errors_rate/uncorrected"])
				assert.Equal(t, int64(3), first.values[prefix+"write_errors_rate/corrected"])
				assert.Equal(t, int64(4), first.values[prefix+"verify_errors_rate/uncorrected"])
			}

			clock.advance(collr.ScanEvery.Duration() + time.Second)
			next := job.collect(t)
			assert.Empty(t, next.created)
			assert.Empty(t, next.removed)
			assert.Equal(t, first.values, next.values)
		})
	}
}

func TestCollector_ExtraDeviceKeepsReportedType(t *testing.T) {
	collr := New()
	collr.ExtraDevices = []ConfigExtraDevice{{Name: "/dev/sda", Type: "sat,12"}}
	collr.exec = &mockSmartctlCliExec{
		scanData: []byte(`{"devices":[]}`),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) {
			return dataTypeSataDeviceHDDSda, nil
		},
	}

	// The SAT command length is not a disk selector.
	out := newTestJob(t, collr).collect(t)
	require.NotEmpty(t, out.created)
	for id, chart := range out.created {
		assert.True(t, strings.HasPrefix(id, "device_sda_type_sat_"), "unexpected chart ID %q", id)
		assert.Equal(t, "sat", chart.Labels["device_type"])
	}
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

func TestCollector_AttachmentIsAtomic(t *testing.T) {
	// A decoded name that collides with another normalized chart invalidates
	// this attachment only. The next valid poll can attach the device.
	bad := replaceFixtureValue(t, dataTypeSataDeviceHDDSda, "Throughput_Performance", "Raw_Read_Error_Rate_normalized")
	collr := New()
	clock := setManualClock(collr)
	mock := prepareMockOkTypeSata()
	read := mock.deviceDataFunc
	mock.deviceDataFunc = func(name, typ, mode string) ([]byte, error) {
		if name == "/dev/sda" {
			return bad, nil
		}
		return read(name, typ, mode)
	}
	collr.exec = mock
	job := newTestJob(t, collr)
	first := job.collect(t)
	require.NotEmpty(t, first.created)
	for _, chart := range first.created {
		assert.Equal(t, "sdc", chart.Labels["device_name"])
	}
	require.Len(t, collr.ChartTemplateSet().Entries(), 1)
	mock.deviceDataFunc = read
	clock.advance(collr.PollDevicesEvery.Duration() + time.Second)
	next := job.collect(t)
	assert.Len(t, next.created, 39)
	assert.Empty(t, next.removed)
	assert.Len(t, collr.ChartTemplateSet().Entries(), 2)
}

func TestCollector_EmitsOnlyChartBackedAttributeMetrics(t *testing.T) {
	collr := New()
	collr.exec = &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return dataTypeSataDeviceHDDSda, nil },
	}
	out := newTestJob(t, collr).collect(t)
	require.Len(t, out.created, 39)
	scalars := 0
	collr.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()).ForEachSeries(func(_ string, _ metrix.LabelView, _ float64) { scalars++ })
	assert.Len(t, out.values, scalars)
	for _, chart := range out.created {
		assert.NotContains(t, chart.Meta.Context, "unknown_attribute")
		assert.False(t, strings.HasSuffix(chart.Meta.Context, "_raw"))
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

func TestCollector_AttributeMetricIdentityMatchesChart(t *testing.T) {
	data := replaceFixtureValue(t, dataTypeSataDeviceHDDSda, "Power_On_Hours", "Power/On_Hours")
	collr := New()
	collr.exec = &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return data, nil },
	}
	out := newTestJob(t, collr).collect(t)
	assert.Contains(t, out.values, "device_sda_type_sat_smart_attr_power_on_hours/power_on_hours")
}

// `smartctl --all` prints the summary error log. `--xall`, which the collector
// runs on Windows, prints the extended comprehensive error log instead and
// falls back to the summary log only when the extended log is unsupported or
// unreadable. The chart and the SMART Disks column show the same count.
func TestCollector_ATASmartErrorLogCount(t *testing.T) {
	const chart = "device_sda_type_sat_ata_smart_error_log_count"

	tests := map[string]struct {
		errorLog  string
		wantChart bool
		wantCount int64
	}{
		"summary log": {
			errorLog:  `{"summary":{"revision":1,"count":3,"logged_count":3}}`,
			wantChart: true,
			wantCount: 3,
		},
		"extended log": {
			errorLog:  `{"extended":{"revision":1,"sectors":2,"count":7,"logged_count":7}}`,
			wantChart: true,
			wantCount: 7,
		},
		"no count": {
			// smartctl omits the count when the log index is invalid.
			errorLog: `{"extended":{"revision":1,"sectors":2}}`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := replaceATASmartErrorLog(t, dataTypeSataDeviceHDDSda, test.errorLog)
			collr := New()
			collr.exec = &mockSmartctlCliExec{
				scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return data, nil },
			}

			out := newTestJob(t, collr).collect(t)

			_, created := out.created[chart]
			count, collected := out.values[chart+"/error_log"]
			assert.Equal(t, test.wantChart, created)
			assert.Equal(t, test.wantChart, collected)
			assert.Equal(t, test.wantCount, count)

			var wantEntries any
			if test.wantChart {
				wantEntries = test.wantCount
			}
			rows := functionRows(t, collr, smartctlfunc.MethodDisks, nil)
			require.Len(t, rows, 1)
			assert.Equal(t, wantEntries, rows[0]["Error log entries"])
		})
	}
}

func replaceATASmartErrorLog(t *testing.T, data []byte, errorLog string) []byte {
	t.Helper()
	var payload map[string]any
	require.NoError(t, json.Unmarshal(data, &payload))
	require.Contains(t, payload, "ata_smart_error_log")
	payload["ata_smart_error_log"] = json.RawMessage(errorLog)
	result, err := json.Marshal(payload)
	require.NoError(t, err)
	return result
}

// Keep one engine for the job so that gaps, removal and recreation cross real
// collection and plan commits.
type testJob struct {
	collector *Collector
	engine    *chartengine.Engine
	source    *collectorapi.ChartTemplateSource
}

func newTestJob(t *testing.T, collr *Collector) *testJob {
	t.Helper()
	engine, err := chartengine.New(chartengine.WithRuntimeStore(nil))
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(collr)
	require.NoError(t, err)
	return &testJob{collector: collr, engine: engine, source: source}
}

func (job *testJob) cycle(t *testing.T) (*chartengine.TemplateSet, error) {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(job.collector.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := job.collector.Collect(t.Context()); err != nil {
		cycle.AbortCycle()
		return nil, err
	}
	set, err := job.source.Capture()
	if err != nil {
		cycle.AbortCycle()
		return nil, err
	}
	return set, cycle.CommitCycleSuccess()
}

type publication struct {
	created map[string]chartengine.CreateChartAction
	removed []string
	values  map[string]int64
	actions []chartengine.EngineAction
}

func (job *testJob) collect(t *testing.T) publication {
	t.Helper()
	set, err := job.cycle(t)
	require.NoError(t, err)
	reader := job.collector.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	attempt, err := job.engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{TemplateSet: set})
	require.NoError(t, err)
	defer attempt.Abort()
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())

	out := publication{
		created: make(map[string]chartengine.CreateChartAction),
		values:  make(map[string]int64),
		actions: plan.Actions,
	}
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			out.created[a.ChartID] = a
		case chartengine.RemoveChartAction:
			out.removed = append(out.removed, a.ChartID)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					out.values[a.ChartID+"/"+v.Name] = v.Int64
				}
			}
		}
	}
	return out
}

// snapshotRows renders one row per published dimension value, with the
// dimension's position in its chart. An empty sample fails the test, so a gap
// cannot pass as a measured zero.
func (out publication) snapshotRows(t *testing.T, fixture string) []string {
	t.Helper()
	var rows []string
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	for _, action := range out.actions {
		switch a := action.(type) {
		case chartengine.CreateDimensionAction:
			dims[[2]string{a.ChartID, a.Name}] = a
		case chartengine.UpdateChartAction:
			chart := out.created[a.ChartID].Meta
			for i, v := range a.Values {
				require.False(t, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
				d := dims[[2]string{a.ChartID, v.Name}]
				rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					fixture, a.ChartID, chart.Context, chart.Family, chart.Title, chart.Type, chart.Units, chart.Priority,
					i, v.Name, d.Algorithm, d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64))
			}
		}
	}
	slices.Sort(rows)
	return rows
}
