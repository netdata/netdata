// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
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

func TestCollector_SSDEndurance(t *testing.T) {
	c := New()
	c.NoCheckPowerMode = "never"
	c.ConcurrentScans = 2
	c.exec = &mockSmartctlCliExec{
		scanData: []byte(`{"devices":[{"name":"/dev/sda","type":"sat"},{"name":"/dev/sdb","type":"scsi"}]}`),
		deviceDataFunc: func(name, _, _ string) ([]byte, error) {
			if name == "/dev/sda" {
				return []byte(ataSSD), nil
			}
			return []byte(sasSSD), nil
		},
	}

	mx := c.Collect(t.Context())
	assert.Equal(t, map[string]int64{
		"device_sda_type_sat_temperature":                32,
		"device_sda_type_sat_percentage_used_endurance":  0,
		"device_sdb_type_scsi_percentage_used_endurance": 20,
	}, mx)
	require.Len(t, *c.Charts(), 3)
	collecttest.TestMetricsHasAllChartsDims(t, c.Charts(), mx)
	for name, typ := range map[string]string{"sda": "sat", "sdb": "scsi"} {
		id := "device_" + name + "_type_" + typ + "_percentage_used_endurance"
		chart := c.Charts().Get(id)
		require.NotNil(t, chart)
		assert.Equal(t, "smartctl.device_percentage_used_endurance", chart.Ctx)
		assert.Equal(t, "percentage", chart.Units)
		assert.Equal(t, name, chartLabelValue(chart, "device_name"))
		require.Len(t, chart.Dims, 1)
		assert.Equal(t, "used", chart.Dims[0].Name)
		assert.Equal(t, id, chart.Dims[0].ID)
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
			c := New()
			c.exec = &mockSmartctlCliExec{
				scanData: deviceScanData(t, "auto", test.protocol, "/dev/sda"),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) {
					return []byte(`{"device":{"name":"/dev/sda","type":"auto","protocol":"` + test.protocol +
						`"},"temperature":{"current":32},` + test.fields + `}`), nil
				},
			}
			assert.Equal(t, map[string]int64{"device_sda_type_auto_temperature": 32}, c.Collect(t.Context()))
			assert.Len(t, *c.Charts(), 1)
		})
	}
}

func TestCollector_SSDEnduranceLifecycle(t *testing.T) {
	const id = "device_sda_type_sat_percentage_used_endurance"
	c := New()
	clock := setManualClock(c)
	var data []byte
	mock := &mockSmartctlCliExec{
		scanData: deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) {
			return data, nil
		},
	}
	c.exec = mock

	poll := func() map[string]int64 {
		clock.advance(c.PollDevicesEvery.Duration() + time.Second)
		return c.Collect(t.Context())
	}
	missing := []byte(`{"smartctl":{"exit_status":4},"device":{"name":"/dev/sda","type":"sat"},"temperature":{"current":32}}`)
	data = missing
	assert.Equal(t, map[string]int64{"device_sda_type_sat_temperature": 32}, poll())
	assert.False(t, c.Charts().Has(id))

	data = replaceFixtureValue(t, []byte(ataSSD), `"value":0`, `"value":3`)
	assert.Equal(t, int64(3), poll()[id])
	chart := c.Charts().Get(id)
	require.NotNil(t, chart)

	data = missing
	assert.NotContains(t, poll(), id)
	assert.False(t, chart.Obsolete)

	data = replaceFixtureValue(t, []byte(ataSSD), `"value":0`, `"value":105`)
	assert.Equal(t, int64(105), poll()[id])
	assert.Len(t, *c.Charts(), 2)
	assert.Same(t, chart, c.Charts().Get(id))

	mock.scanData = []byte(`{"devices":[]}`)
	clock.advance(c.ScanEvery.Duration())
	assert.Empty(t, poll())
	assert.True(t, chart.Obsolete)
}

// Measure steady device polls including JSON handling, excluding external command latency.
func BenchmarkDevicePoll(b *testing.B) {
	withReading := func(data []byte, field string) []byte {
		prefix := bytes.TrimSuffix(bytes.TrimSpace(data), []byte("}"))
		return append(bytes.Clone(prefix), ","+field+"}"...)
	}
	for name, data := range map[string][]byte{
		"ATA": dataTypeSataDeviceSSDSdc,
		"ATAEndurance": withReading(dataTypeSataDeviceSSDSdc,
			`"ata_device_statistics":{"pages":[{"number":7,"table":[{"offset":8,"value":3,"flags":{"valid":true}}]}]}`),
		"SASEndurance": withReading(dataTypeScsiDeviceSda, `"scsi_percentage_used_endurance_indicator":20`),
		"NVMe":         dataTypeNvmeDeviceNvme0,
	} {
		b.Run(name, func(b *testing.B) {
			c := New()
			c.NoCheckPowerMode = "never"
			c.exec = &mockSmartctlCliExec{
				scanData:       []byte(`{"devices":[{"name":"/dev/sda","type":"auto"}]}`),
				deviceDataFunc: func(_, _, _ string) ([]byte, error) { return data, nil },
			}
			ctx := b.Context()
			if len(c.Collect(ctx)) == 0 {
				b.Fatal("empty initial poll")
			}
			b.ReportAllocs()
			for b.Loop() {
				c.forceDevicePoll = true
				c.Collect(ctx)
			}
		})
	}
}
