// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Reduced smartctl JSON shapes from smartmontools/smartmontools#468 (ATA)
// and prometheus-community/smartctl_exporter#347 (SAS).
const (
	ataSSD = `{
		"smartctl":{"exit_status":0},
		"device":{"name":"/dev/sda","type":"sat","protocol":"ATA"},
		"temperature":{"current":32},
		"ata_device_statistics":{"pages":[
			{"number":1,"table":[{"offset":8,"value":128}]},
			{"number":7,"name":"Solid State Device Statistics","table":[
				{"offset":8,"name":"Percentage Used Endurance Indicator","size":1,"value":0,"flags":{"valid":true}}
			]}
		]}
	}`
	sasSSD = `{
		"smartctl":{"exit_status":0},
		"device":{"name":"/dev/sdb","type":"scsi","protocol":"SCSI"},
		"scsi_percentage_used_endurance_indicator":20
	}`
)

func prepareMockSSD() *mockSmartctlCliExec {
	return &mockSmartctlCliExec{
		scanData: []byte(`{"devices":[{"name":"/dev/sda","type":"sat"},{"name":"/dev/sdb","type":"scsi"}]}`),
		deviceDataFunc: func(name, _, _ string) ([]byte, error) {
			if name == "/dev/sda" {
				return []byte(ataSSD), nil
			}
			return []byte(sasSSD), nil
		},
	}
}

func TestCollector_SSDMissingReading(t *testing.T) {
	for name, test := range map[string]struct {
		protocol string
		fields   string
	}{
		"only vendor estimate": {"ATA", `"endurance_used":{"current_percent":30}`},
		"another statistic":    {"ATA", `"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":16,"value":9}]}]}`},
		"missing value":        {"ATA", `"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"flags":{"valid":false}}]}]}`},
		"invalid statistic":    {"ATA", `"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"value":0,"flags":{"valid":false}}]}]}`},
		"null":                 {"SCSI", `"scsi_percentage_used_endurance_indicator":null`},
		"malformed":            {"SCSI", `"scsi_percentage_used_endurance_indicator":"unknown"`},
		"fraction":             {"SCSI", `"scsi_percentage_used_endurance_indicator":2.5`},
		"outside byte range":   {"SCSI", `"scsi_percentage_used_endurance_indicator":256`},
	} {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.exec = &mockSmartctlCliExec{
				scanData: deviceScanData(t, "auto", test.protocol, "/dev/sda"),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) {
					return []byte(`{"device":{"name":"/dev/sda","type":"auto","protocol":"` + test.protocol +
						`"},"temperature":{"current":32},` + test.fields + `}`), nil
				},
			}
			out := newTestJob(t, collr).collect(t)
			assert.Equal(t, map[string]int64{"device_sda_type_auto_temperature/temperature": 32}, out.values)
			assert.Len(t, out.created, 1)
		})
	}
}

func TestCollector_SSDEnduranceLifecycle(t *testing.T) {
	const id = "device_sda_type_sat_percentage_used_endurance"
	collr := New()
	clock := setManualClock(collr)
	var data []byte
	mock := &mockSmartctlCliExec{
		scanData: deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) {
			return data, nil
		},
	}
	collr.exec = mock

	job := newTestJob(t, collr)
	poll := func() publication {
		clock.advance(collr.PollDevicesEvery.Duration() + time.Second)
		return job.collect(t)
	}
	missing := []byte(`{"smartctl":{"exit_status":4},"device":{"name":"/dev/sda","type":"sat"},"temperature":{"current":32}}`)
	data = missing
	first := poll()
	assert.Equal(t, map[string]int64{"device_sda_type_sat_temperature/temperature": 32}, first.values)
	assert.NotContains(t, first.created, id)

	data = replaceFixtureValue(t, []byte(ataSSD), `"value":0`, `"value":3`)
	data = replaceFixtureValue(t, data, `"temperature":`, `"model_name":"SSD","serial_number":"disk-b","temperature":`)
	late := poll()
	assert.Equal(t, int64(3), late.values[id+"/used"])
	require.Contains(t, late.created, id)
	assert.Len(t, late.created, 1)
	assert.Equal(t, "SSD", late.created[id].Labels["model_name"])
	assert.Equal(t, "disk-b", late.created[id].Labels["serial_number"])

	data = missing
	for range 24 {
		out := poll()
		assert.NotContains(t, out.values, id+"/used")
		assert.Empty(t, out.removed)
		assert.Empty(t, out.created)
	}
	data = replaceFixtureValue(t, []byte(ataSSD), `"value":0`, `"value":105`)
	recovered := poll()
	assert.Equal(t, int64(105), recovered.values[id+"/used"])
	assert.Empty(t, recovered.created)

	mock.scanData = []byte(`{"devices":[]}`)
	clock.advance(collr.ScanEvery.Duration())
	empty := poll()
	assert.Empty(t, empty.values)
	assert.ElementsMatch(t, []string{id, "device_sda_type_sat_temperature"}, empty.removed)
}
