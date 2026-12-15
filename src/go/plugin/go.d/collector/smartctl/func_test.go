// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/smartctl/smartctlfunc"
)

const lowPowerResponse = `{
  "smartctl": {
    "messages": [{"string": "Device is in STANDBY mode, exit(2)", "severity": "information"}],
    "exit_status": 2
  },
  "device": {"name": "/dev/sda", "info_name": "/dev/sda [SAT]", "type": "sat", "protocol": "ATA"}
}`

func TestFunctions_WaitForTheFirstScan(t *testing.T) {
	collr := New()
	for _, method := range []string{smartctlfunc.MethodDisks, smartctlfunc.MethodAttributes} {
		resp := collr.funcRouter.Handle(t.Context(), method, nil)
		assert.Equal(t, 503, resp.Status, method)
	}
}

func TestFunctions_Disks(t *testing.T) {
	tests := map[string]struct {
		scan   []byte
		device []byte
		want   map[string]any
	}{
		"ATA hard disk": {
			scan:   deviceScanData(t, "sat", "ATA", "/dev/sda"),
			device: dataTypeSataDeviceHDDSda,
			want: map[string]any{
				"Key":               "/dev/sda|sat",
				"Device":            "/dev/sda",
				"Type":              "sat",
				"Protocol":          "ATA",
				"Model":             "WDC WD181KRYZ-01AGBB0",
				"Serial":            "REDACTED",
				"Firmware":          "REDACTED",
				"Capacity":          int64(18000207937536),
				"Media":             "HDD",
				"Rotation rate":     int64(7200),
				"SMART health":      "Passed",
				"Problems":          "None",
				"Temperature":       int64(49),
				"Power-on time":     int64(29678400),
				"Endurance used":    nil,
				"Power cycles":      int64(12),
				"Error log entries": int64(0),
				"Last self-test":    "completed without error",
				"Available spare":   nil,
				"Media errors":      nil,
				"Grown defects":     nil,
				"WWN":               "5 000cca 2b6f3bfe2",
				"Link speed":        "6.0 Gb/s",
				"Max link speed":    "6.0 Gb/s",
				"State":             "OK",
				"Message":           nil,
				"Read at":           testClockMillis,
				"Checked at":        testClockMillis,
				"severity":          "normal",
			},
		},
		"NVMe device with critical warnings": {
			scan: nvmeScanData(t, "/dev/nvme0"),
			device: replaceFixtureValue(t, replaceFixtureValue(t, dataTypeNvmeDeviceNvme0,
				`"critical_warning": 0`, `"critical_warning": 69`),
				`"media_errors": 0`, `"media_errors": 3`),
			want: map[string]any{
				"Key":      "/dev/nvme0|nvme",
				"Device":   "/dev/nvme0",
				"Type":     "nvme",
				"Protocol": "NVMe",
				"Model":    "Seagate FireCuda 530 ZP4000GM30023",
				"Serial":   "REDACTED",
				"Firmware": "REDACTED",
				"Capacity": int64(4000787030016),
				"Media":    "SSD",
				// Bits 0, 2 and 6: the last one has no name in the NVMe base specification.
				"Problems": "NVMe available spare below threshold; NVMe reliability degraded; " +
					"NVMe critical warning bit 6",
				"Rotation rate":     nil,
				"SMART health":      "Passed",
				"Temperature":       int64(39),
				"Power-on time":     int64(11206800),
				"Endurance used":    int64(0),
				"Power cycles":      int64(2),
				"Error log entries": int64(4),
				"Last self-test":    nil,
				"Available spare":   int64(100),
				"Media errors":      int64(3),
				"Grown defects":     nil,
				"WWN":               nil,
				"Link speed":        nil,
				"Max link speed":    nil,
				"State":             "OK",
				"Message":           nil,
				"Read at":           testClockMillis,
				"Checked at":        testClockMillis,
				"severity":          "critical",
			},
		},
		"SCSI disk": {
			scan:   deviceScanData(t, "scsi", "SCSI", "/dev/sda"),
			device: dataTypeScsiDeviceSda,
			want: map[string]any{
				"Key":               "/dev/sda|scsi",
				"Device":            "/dev/sda",
				"Type":              "scsi",
				"Protocol":          "SCSI",
				"Model":             "REDACTED",
				"Serial":            "REDACTED",
				"Firmware":          "REDACTED",
				"Capacity":          int64(4000787030016),
				"Media":             "HDD",
				"Rotation rate":     int64(7200),
				"SMART health":      "Passed",
				"Problems":          "None",
				"Temperature":       int64(34),
				"Power-on time":     int64(5908920),
				"Endurance used":    nil,
				"Power cycles":      int64(4),
				"Error log entries": nil,
				"Last self-test":    nil,
				"Available spare":   nil,
				"Media errors":      nil,
				"Grown defects":     int64(0),
				"WWN":               "REDACTED",
				"Link speed":        nil,
				"Max link speed":    nil,
				"State":             "OK",
				"Message":           nil,
				"Read at":           testClockMillis,
				"Checked at":        testClockMillis,
				"severity":          "normal",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.NoCheckPowerMode = "never" // keep the scanned type
			setManualClock(collr)
			collr.exec = &mockSmartctlCliExec{
				scanData:       test.scan,
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return test.device, nil },
			}
			newTestJob(t, collr).collect(t)

			assert.Equal(t, []map[string]any{test.want}, functionRows(t, collr, smartctlfunc.MethodDisks, nil))
		})
	}
}

func TestFunctions_DiskProblems(t *testing.T) {
	failing := failFirstAttribute(dataTypeSataDeviceHDDSda, "now")
	failedBefore := failFirstAttribute(dataTypeSataDeviceHDDSda, "past")
	tests := map[string]struct {
		device       []byte
		wantProblems string
		wantSeverity string
	}{
		"attribute failing now": {
			device:       failing,
			wantProblems: "Raw_Read_Error_Rate failing now",
			wantSeverity: "critical",
		},
		"attribute failed in the past": {
			device:       failedBefore,
			wantProblems: "Raw_Read_Error_Rate failed in the past",
			wantSeverity: "warning",
		},
		"failed health check before a past failure": {
			device: replaceFixtureValue(t, failedBefore, `"passed": true
  },
  "ata_smart_data"`, `"passed": false
  },
  "ata_smart_data"`),
			wantProblems: "SMART health check failed; Raw_Read_Error_Rate failed in the past",
			wantSeverity: "critical",
		},
		"failed self-test": {
			device: replaceFixtureValue(t, dataTypeSataDeviceHDDSda,
				`"string": "completed without error",
        "passed": true`,
				`"string": "completed: read failure",
        "passed": false`),
			wantProblems: "last self-test failed: completed: read failure",
			wantSeverity: "critical",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			setManualClock(collr)
			collr.exec = &mockSmartctlCliExec{
				scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return test.device, nil },
			}
			newTestJob(t, collr).collect(t)

			rows := functionRows(t, collr, smartctlfunc.MethodDisks, nil)
			require.Len(t, rows, 1)
			assert.Equal(t, test.wantProblems, rows[0]["Problems"])
			assert.Equal(t, test.wantSeverity, rows[0]["severity"])
		})
	}
}

func TestFunctions_Attributes(t *testing.T) {
	collr := New()
	setManualClock(collr)
	collr.exec = prepareMockOkTypeSata()
	newTestJob(t, collr).collect(t)

	all := functionRows(t, collr, smartctlfunc.MethodAttributes, nil)
	assert.Len(t, all, 18+25)

	rows := functionRows(t, collr, smartctlfunc.MethodAttributes, map[string][]string{"device": {"/dev/sda|sat"}})
	require.Len(t, rows, 18)
	byID := make(map[int64]map[string]any, len(rows))
	for _, row := range rows {
		assert.Equal(t, "/dev/sda", row["Device"])
		byID[row["ID"].(int64)] = row
	}
	assert.Equal(t, map[string]any{
		"Key":         "/dev/sda|sat|3",
		"Device":      "/dev/sda",
		"Model":       "WDC WD181KRYZ-01AGBB0",
		"ID":          int64(3),
		"Attribute":   "Spin_Up_Time",
		"Value":       int64(86),
		"Worst":       int64(86),
		"Threshold":   int64(1),
		"Margin":      int64(85),
		"Raw":         "281 (Average 279)",
		"Raw value":   int64(281),
		"Type":        "Pre-fail",
		"Updated":     "Always",
		"When failed": nil,
		"Read at":     testClockMillis,
		"severity":    "normal",
	}, byID[3])
	// A zero threshold never fails, so there is no margin.
	assert.Equal(t, map[string]any{
		"Key":         "/dev/sda|sat|198",
		"Device":      "/dev/sda",
		"Model":       "WDC WD181KRYZ-01AGBB0",
		"ID":          int64(198),
		"Attribute":   "Offline_Uncorrectable",
		"Value":       int64(100),
		"Worst":       int64(100),
		"Threshold":   int64(0),
		"Margin":      nil,
		"Raw":         "0",
		"Raw value":   int64(0),
		"Type":        "Old age",
		"Updated":     "Offline",
		"When failed": nil,
		"Read at":     testClockMillis,
		"severity":    "normal",
	}, byID[198])
}

func TestFunctions_AttributesWhenFailed(t *testing.T) {
	tests := map[string]struct {
		whenFailed   string
		wantDisplay  any
		wantSeverity string
	}{
		"failing now":   {whenFailed: "now", wantDisplay: "Now", wantSeverity: "critical"},
		"failed before": {whenFailed: "past", wantDisplay: "In the past", wantSeverity: "warning"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			device := failFirstAttribute(dataTypeSataDeviceHDDSda, test.whenFailed)
			collr := New()
			setManualClock(collr)
			collr.exec = &mockSmartctlCliExec{
				scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return device, nil },
			}
			newTestJob(t, collr).collect(t)

			rows := functionRows(t, collr, smartctlfunc.MethodAttributes, nil)
			require.NotEmpty(t, rows)
			assert.Equal(t, "Raw_Read_Error_Rate", rows[0]["Attribute"])
			assert.Equal(t, test.wantDisplay, rows[0]["When failed"])
			assert.Equal(t, test.wantSeverity, rows[0]["severity"])
		})
	}
}

// The tables follow each poll outcome and keep the last successful reading
// until a rescan drops the device.
func TestFunctions_FollowPollOutcomes(t *testing.T) {
	collr := New()
	clock := setManualClock(collr)
	type answer struct {
		data []byte
		err  error
	}
	current := answer{
		data: dataTypeSataDeviceHDDSda,
	}
	mock := &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return current.data, current.err },
	}
	collr.exec = mock
	job := newTestJob(t, collr)
	job.collect(t)
	readAt := clock.now.UnixMilli()

	pollState := func() map[string]any {
		t.Helper()
		rows := functionRows(t, collr, smartctlfunc.MethodDisks, nil)
		require.Len(t, rows, 1)
		row := rows[0]
		return map[string]any{
			"State":       row["State"],
			"Message":     row["Message"],
			"Read at":     row["Read at"],
			"Checked at":  row["Checked at"],
			"Temperature": row["Temperature"],
			"severity":    row["severity"],
		}
	}
	nextPoll := func() int64 {
		clock.advance(collr.PollDevicesEvery.Duration() + time.Second)
		_, _ = job.cycle(t) // a cycle without a readable disk fails; its snapshot still updates
		return clock.now.UnixMilli()
	}

	current = answer{
		data: []byte(lowPowerResponse),
	}
	checkedAt := nextPoll()
	assert.Equal(t, map[string]any{
		"State":       "Low power",
		"Message":     "Device is in STANDBY mode, exit(2)",
		"Read at":     readAt,
		"Checked at":  checkedAt,
		"Temperature": int64(49),
		"severity":    "normal",
	}, pollState())

	current = answer{
		err: fmt.Errorf("timeout"),
	}
	checkedAt = nextPoll()
	assert.Equal(t, map[string]any{
		"State":       "Failed",
		"Message":     "failed to get device info for '/dev/sda' type 'sat': timeout",
		"Read at":     readAt,
		"Checked at":  checkedAt,
		"Temperature": int64(49),
		"severity":    "warning",
	}, pollState())

	current = answer{
		data: dataTypeSataDeviceHDDSda,
	}
	checkedAt = nextPoll()
	assert.Equal(t, map[string]any{
		"State":       "OK",
		"Message":     nil,
		"Read at":     checkedAt,
		"Checked at":  checkedAt,
		"Temperature": int64(49),
		"severity":    "normal",
	}, pollState())

	mock.scanData = deviceScanData(t, "sat", "ATA", "/dev/sdb")
	clock.advance(collr.ScanEvery.Duration() + time.Second)
	_, _ = job.cycle(t)
	rows := functionRows(t, collr, smartctlfunc.MethodDisks, nil)
	require.Len(t, rows, 1)
	assert.Equal(t, "/dev/sdb|sat", rows[0]["Key"])
	assert.NotContains(t, collr.reports, "/dev/sda|sat")
}

func TestFunctions_DeviceSelector(t *testing.T) {
	collr := New()
	setManualClock(collr)
	collr.exec = prepareMockOkTypeSata()
	newTestJob(t, collr).collect(t)

	params, err := collr.funcRouter.MethodParams(t.Context(), smartctlfunc.MethodAttributes)
	require.NoError(t, err)
	require.Len(t, params, 1)
	assert.Equal(t, funcapi.ParamConfig{
		ID:        "device",
		Name:      "Device",
		Help:      "Show the attributes of one device",
		Selection: funcapi.ParamSelect,
		Options: []funcapi.ParamOption{
			{ID: "all", Name: "All devices", Default: true},
			{ID: "/dev/sda|sat", Name: "/dev/sda (sat)"},
			{ID: "/dev/sdc|sat", Name: "/dev/sdc (sat)"},
		},
		DependsOn: []string{funcapi.JobParamID},
	}, params[0])

	resp := collr.funcRouter.Handle(t.Context(), smartctlfunc.MethodDisks, nil)
	require.Len(t, resp.RowLinks, 1)
	require.NoError(t, funcapi.ValidateRowLinks(resp.RowLinks, resp.Columns, params))
	assert.Equal(t, "smartctl:attributes", resp.RowLinks[0].Function)
}

// Both tables, in the envelope jobmgr/functions sends, match the Function UI
// schema, also when NVMe devices leave the attribute table empty.
func TestFunctions_MatchUISchema(t *testing.T) {
	raw, err := os.ReadFile("../../../../../plugins.d/FUNCTION_UI_SCHEMA.json")
	require.NoError(t, err)
	var schemaDocument any
	require.NoError(t, json.Unmarshal(raw, &schemaDocument))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("function.json", schemaDocument))
	schema, err := compiler.Compile("function.json")
	require.NoError(t, err)

	jobParam := funcapi.ParamConfig{
		ID:        funcapi.JobParamID,
		Name:      "Instance",
		Selection: funcapi.ParamSelect,
		Options:   []funcapi.ParamOption{{ID: "local", Name: "local", Default: true}},
	}
	for name, mock := range map[string]func() *mockSmartctlCliExec{
		"ATA":  prepareMockOkTypeSata,
		"NVMe": prepareMockOkTypeNvme,
	} {
		collr := New()
		setManualClock(collr)
		collr.exec = mock()
		newTestJob(t, collr).collect(t)
		for _, method := range smartctlMethods() {
			t.Run(name+"/"+method.ID, func(t *testing.T) {
				params, err := collr.funcRouter.MethodParams(t.Context(), method.ID)
				require.NoError(t, err)
				resp := collr.funcRouter.Handle(t.Context(), method.ID, funcapi.ResolveParams(params, nil))
				require.Equal(t, 200, resp.Status)
				params = append(funcapi.MergeParamConfigs(params, resp.RequiredParams), jobParam)
				require.NoError(t, funcapi.ValidateParamDependencies(params))
				require.NoError(t, funcapi.ValidateRowLinks(resp.RowLinks, resp.Columns, params))

				required := make([]map[string]any, 0, len(params))
				accepted := make([]string, 0, len(params))
				for _, param := range params {
					required = append(required, param.RequiredParam())
					accepted = append(accepted, param.ID)
				}
				payload := map[string]any{
					"v":                   3,
					"update_every":        method.UpdateEvery,
					"status":              resp.Status,
					"type":                method.ResponseType,
					"has_history":         false,
					"help":                resp.Help,
					"accepted_params":     accepted,
					"required_params":     required,
					"columns":             resp.Columns,
					"data":                resp.Data,
					"default_sort_column": resp.DefaultSortColumn,
				}
				if len(resp.RowLinks) != 0 {
					payload["row_links"] = resp.RowLinks
				}
				wire, err := json.Marshal(payload)
				require.NoError(t, err)
				var document any
				require.NoError(t, json.Unmarshal(wire, &document))
				assert.NoError(t, schema.Validate(document))
			})
		}
	}
}

// Under concurrent polls, each disk's times are when its own read finished,
// not when the batch was processed.
func TestFunctions_ConcurrentPollTimes(t *testing.T) {
	base := time.Unix(1700000000, 0)
	var elapsed atomic.Int64 // seconds of simulated smartctl run time
	sdaStamped := make(chan struct{})
	var stampOnce sync.Once

	collr := New()
	collr.ConcurrentScans = 2
	collr.now = func() time.Time {
		seconds := elapsed.Load()
		if seconds == 1 {
			stampOnce.Do(func() { close(sdaStamped) })
		}
		return base.Add(time.Duration(seconds) * time.Second)
	}
	mock := prepareMockOkTypeSata()
	readDevice := mock.deviceDataFunc
	mock.deviceDataFunc = func(deviceName, deviceType, powerMode string) ([]byte, error) {
		switch deviceName {
		case "/dev/sda":
			elapsed.Store(1)
		case "/dev/sdc":
			// sdc finishes after sda's time is taken. The timeout makes the
			// test fail instead of hang when no time is taken per read.
			select {
			case <-sdaStamped:
			case <-time.After(time.Second):
			}
			elapsed.Store(2)
		}
		return readDevice(deviceName, deviceType, powerMode)
	}
	collr.exec = mock
	newTestJob(t, collr).collect(t)

	readAt := make(map[any]any)
	for _, row := range functionRows(t, collr, smartctlfunc.MethodDisks, nil) {
		assert.Equal(t, row["Read at"], row["Checked at"])
		readAt[row["Device"]] = row["Read at"]
	}
	assert.Equal(t, map[any]any{
		"/dev/sda": base.Add(time.Second).UnixMilli(),
		"/dev/sdc": base.Add(2 * time.Second).UnixMilli(),
	}, readAt)
}

const testClockMillis = int64(1700000000000)

// failFirstAttribute sets when_failed of the first attribute, Raw_Read_Error_Rate.
func failFirstAttribute(data []byte, whenFailed string) []byte {
	return bytes.Replace(data, []byte(`"when_failed": ""`), []byte(fmt.Sprintf(`"when_failed": %q`, whenFailed)), 1)
}

// functionRows serves method with the given selections and returns its rows
// keyed by column name, with the row severity under "severity".
func functionRows(t *testing.T, collr *Collector, method string, values map[string][]string) []map[string]any {
	t.Helper()
	params, err := collr.funcRouter.MethodParams(t.Context(), method)
	require.NoError(t, err)
	resp := collr.funcRouter.Handle(t.Context(), method, funcapi.ResolveParams(params, values))
	require.Equal(t, 200, resp.Status, resp.Message)

	names := make([]string, len(resp.Columns))
	for name, col := range resp.Columns {
		names[col.(map[string]any)["index"].(int)] = name
	}
	var rows []map[string]any
	for _, data := range resp.Data.([][]any) {
		require.Len(t, data, len(names))
		row := make(map[string]any, len(names))
		for i, name := range names {
			if name == "rowOptions" {
				row["severity"] = data[i].(map[string]string)["severity"]
				continue
			}
			row[name] = data[i]
		}
		rows = append(rows, row)
	}
	return rows
}

// Device keys are literal option IDs. A controller device type contains a
// comma, which JSON selections carry unchanged.
func TestFunctions_DeviceTypeWithComma(t *testing.T) {
	collr := New()
	setManualClock(collr)
	collr.ExtraDevices = []ConfigExtraDevice{{Name: "/dev/bus/0", Type: "megaraid,0"}}
	device := replaceFixtureValue(t, replaceFixtureValue(t, dataTypeSataDeviceHDDSda,
		`"name": "/dev/sda"`, `"name": "/dev/bus/0"`),
		`"type": "sat"`, `"type": "megaraid,0"`)
	collr.exec = &mockSmartctlCliExec{
		scanData:       []byte(`{"devices": []}`),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return device, nil },
	}
	newTestJob(t, collr).collect(t)

	disksRows := functionRows(t, collr, smartctlfunc.MethodDisks, nil)
	require.Len(t, disksRows, 1)
	assert.Equal(t, "/dev/bus/0|megaraid,0", disksRows[0]["Key"])

	selected := map[string][]string{"device": {"/dev/bus/0|megaraid,0"}}
	assert.Len(t, functionRows(t, collr, smartctlfunc.MethodAttributes, selected), 18)
}

// Every poll outcome that reads no disk data says why.
func TestFunctions_PollOutcomes(t *testing.T) {
	noSuchDevice := `{"smartctl": {"exit_status": 2, "messages": [` +
		`{"string": "Smartctl open device: /dev/sda [SAT] failed: No such device", "severity": "error"}]}}`
	openFailed := `{"smartctl": {"exit_status": 2, "messages": [` +
		`{"string": "Smartctl open device: /dev/sda [SAT] failed: Permission denied", "severity": "error"}]}}`
	tests := map[string]struct {
		data        string
		err         error
		wantState   string
		wantMessage string
	}{
		"device no longer exists": {
			data:        noSuchDevice,
			err:         fmt.Errorf("exit status 2"),
			wantState:   "Failed",
			wantMessage: "smartctl reported that the device no longer exists",
		},
		"device open failed": {
			data:        openFailed,
			err:         fmt.Errorf("exit status 2"),
			wantState:   "Failed",
			wantMessage: "failed to get device info for '/dev/sda' type 'sat': exit status 2",
		},
		"output without identity": {
			data:        `{"smartctl": {"exit_status": 0}}`,
			wantState:   "Failed",
			wantMessage: "smartctl output does not name the device and its type",
		},
		"low-power mode": {
			data:        lowPowerResponse,
			wantState:   "Low power",
			wantMessage: "Device is in STANDBY mode, exit(2)",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			setManualClock(collr)
			collr.exec = &mockSmartctlCliExec{
				scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return []byte(test.data), test.err },
			}
			_, _ = newTestJob(t, collr).cycle(t) // no readable disk: the cycle fails after publishing

			rows := functionRows(t, collr, smartctlfunc.MethodDisks, nil)
			require.Len(t, rows, 1)
			assert.Equal(t, map[string]any{
				"State":      test.wantState,
				"Message":    test.wantMessage,
				"Read at":    nil,
				"Checked at": testClockMillis,
				"Model":      nil,
			}, map[string]any{
				"State":      rows[0]["State"],
				"Message":    rows[0]["Message"],
				"Read at":    rows[0]["Read at"],
				"Checked at": rows[0]["Checked at"],
				"Model":      rows[0]["Model"],
			})
		})
	}
}

// Two scanned devices that answer with one identity cannot both be attached;
// the second says so.
func TestFunctions_IdentityCollision(t *testing.T) {
	collr := New()
	setManualClock(collr)
	collr.exec = &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda", "/dev/sdb"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return dataTypeSataDeviceHDDSda, nil },
	}
	newTestJob(t, collr).collect(t)

	states := make(map[string]int)
	for _, row := range functionRows(t, collr, smartctlfunc.MethodDisks, nil) {
		states[row["State"].(string)]++
		if row["State"] == "Failed" {
			assert.Contains(t, row["Message"], "device identity collides with already attached device")
		}
	}
	assert.Equal(t, map[string]int{"OK": 1, "Failed": 1}, states)
}

// Concurrent polls publish the same tables as sequential ones.
func TestFunctions_ConcurrentPolls(t *testing.T) {
	tables := func(concurrentScans int) [][]map[string]any {
		collr := New()
		collr.ConcurrentScans = concurrentScans
		setManualClock(collr)
		collr.exec = prepareMockOkTypeSata()
		newTestJob(t, collr).collect(t)
		return [][]map[string]any{
			functionRows(t, collr, smartctlfunc.MethodDisks, nil),
			functionRows(t, collr, smartctlfunc.MethodAttributes, nil),
		}
	}
	assert.Equal(t, tables(0), tables(2))
}
