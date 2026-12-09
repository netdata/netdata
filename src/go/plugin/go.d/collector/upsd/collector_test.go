// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Cleanup(t *testing.T) {
	collr := New()

	require.NotPanics(t, func() { collr.Cleanup(context.Background()) })

	mock := &mockUpsdConn{}
	collr.newUpsdConn = func(Config) upsdConn { return mock }

	require.NoError(t, collr.Init(context.Background()))
	require.NoError(t, collectCycle(t, collr))
	require.NotPanics(t, func() { collr.Cleanup(context.Background()) })
	assert.True(t, mock.calledDisconnect)
	mock.calledDisconnect = false
	collr.Cleanup(t.Context())
	assert.False(t, mock.calledDisconnect)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			wantFail: false,
			config:   New().Config,
		},
		"fails when 'address' option not set": {
			wantFail: true,
			config:   Config{Address: ""},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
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

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		mock     mockUpsdConn
		wantFail bool
	}{
		"three UPSs":      {},
		"empty inventory": {mock: mockUpsdConn{units: []upsUnit{}}, wantFail: true},
		"only unreadable readings": {
			mock:     mockUpsdConn{units: []upsUnit{{name: "lab", vars: map[string]string{varUpsLoad: "unknown"}}}},
			wantFail: true,
		},
		"only rated power": {
			mock: mockUpsdConn{units: []upsUnit{{name: "lab", vars: map[string]string{varUpsRealPowerNominal: "800"}}}},
		},
		"connection failure":     {mock: mockUpsdConn{errOnConnect: true}, wantFail: true},
		"authentication failure": {mock: mockUpsdConn{errOnAuthenticate: true}, wantFail: true},
		"list failure":           {mock: mockUpsdConn{errOnUpsUnits: true}, wantFail: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := collectorWithConn(t, &tc.mock)
			c.Username, c.Password = "test", "test"
			err := c.Check(t.Context())
			if tc.wantFail {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func collectorWithConn(t *testing.T, mock upsdConn) *Collector {
	t.Helper()
	c := New()
	c.newUpsdConn = func(Config) upsdConn { return mock }
	require.NoError(t, c.Init(t.Context()))
	return c
}

func TestCollector_Collect(t *testing.T) {
	c := collectorWithConn(t, &mockUpsdConn{})
	require.NoError(t, collectCycle(t, c))
	got := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		unit, _ := labels.Get("ups_name")
		if got[unit] == nil {
			got[unit] = make(map[string]float64)
		}
		if strings.HasPrefix(name, "ups_status_") && value == 0 {
			return
		}
		got[unit][name] = value
	})
	assert.Equal(t, map[string]map[string]float64{
		"pr3000": {
			"battery_charge_value":          10000,
			"battery_runtime_value":         110800,
			"battery_voltage_value":         5990,
			"battery_voltage_nominal_value": 4800,
			"input_voltage_value":           22500,
			"input_voltage_nominal_value":   23000,
			"output_voltage_value":          22500,
			"ups_load_value":                2800,
			"ups_load_usage_value":          84000,
			"ups_status_ol":                 1,
		},
		"cp1500": {
			"battery_charge_value":          10000,
			"battery_runtime_value":         489000,
			"battery_voltage_value":         2400,
			"battery_voltage_nominal_value": 2400,
			"input_voltage_value":           22700,
			"input_voltage_nominal_value":   23000,
			"output_voltage_value":          26000,
			"ups_load_value":                800,
			"ups_load_usage_value":          4300,
			"ups_status_ol":                 1,
		},
		"cp1600": {
			"battery_charge_value":          10000,
			"battery_runtime_value":         197000,
			"battery_voltage_value":         5480,
			"battery_voltage_nominal_value": 4800,
			"ups_status_ol":                 1,
		},
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Reconnect(t *testing.T) {
	for name, tc := range map[string]struct {
		mock          *mockUpsdConn
		wantReconnect bool
	}{
		"transport failure":      {mock: &mockUpsdConn{errOnUpsUnits: true}, wantReconnect: true},
		"NUT command failure":    {mock: &mockUpsdConn{commandErrOnUpsUnits: true}},
		"authentication failure": {mock: &mockUpsdConn{errOnAuthenticate: true}, wantReconnect: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := collectorWithConn(t, tc.mock)
			c.Username, c.Password = "test", "test"
			require.Error(t, collectCycle(t, c))
			assert.Equal(t, tc.wantReconnect, tc.mock.calledDisconnect)
			tc.mock.calledConnect = false
			tc.mock.errOnUpsUnits, tc.mock.commandErrOnUpsUnits, tc.mock.errOnAuthenticate = false, false, false
			require.NoError(t, collectCycle(t, c))
			assert.Equal(t, tc.wantReconnect, tc.mock.calledConnect)
			assert.True(t, tc.mock.calledAuthenticate)
		})
	}
}

type mockUpsdConn struct {
	units                []upsUnit
	errOnConnect         bool
	errOnAuthenticate    bool
	errOnUpsUnits        bool
	commandErrOnUpsUnits bool

	calledConnect      bool
	calledDisconnect   bool
	calledAuthenticate bool
}

func (m *mockUpsdConn) connect() error {
	m.calledConnect = true
	if m.errOnConnect {
		return errors.New("mock error on connect()")
	}
	return nil
}

func (m *mockUpsdConn) disconnect() error {
	m.calledDisconnect = true
	return nil
}

func (m *mockUpsdConn) authenticate(_, _ string) error {
	m.calledAuthenticate = true
	if m.errOnAuthenticate {
		return errors.New("mock error on authenticate()")
	}
	return nil
}

func (m *mockUpsdConn) upsUnits() ([]upsUnit, error) {
	if m.errOnUpsUnits {
		return nil, errors.New("mock error on upsUnits()")
	}
	if m.commandErrOnUpsUnits {
		return nil, fmt.Errorf("%w: mock command error on upsUnits()", errUpsdCommand)
	}

	if m.units != nil {
		return m.units, nil
	}
	upsUnits := []upsUnit{
		{
			name: "pr3000",
			vars: map[string]string{
				"battery.charge":                "100",
				"battery.charge.warning":        "35",
				"battery.mfr.date":              "CPS",
				"battery.runtime":               "1108",
				"battery.runtime.low":           "300",
				"battery.type":                  "PbAcid",
				"battery.voltage":               "59.9",
				"battery.voltage.nominal":       "48",
				"device.mfr":                    "CPS",
				"device.model":                  "PR3000ERT2U",
				"device.serial":                 "P11MQ2000041",
				"device.type":                   "ups",
				"driver.name":                   "usbhid-ups",
				"driver.parameter.pollfreq":     "30",
				"driver.parameter.pollinterval": "2",
				"driver.parameter.port":         "auto",
				"driver.parameter.synchronous":  "no",
				"driver.version":                "2.7.4",
				"driver.version.data":           "CyberPower HID 0.4",
				"driver.version.internal":       "0.41",
				"input.voltage":                 "225.0",
				"input.voltage.nominal":         "230",
				"output.voltage":                "225.0",
				"ups.beeper.status":             "enabled",
				"ups.delay.shutdown":            "20",
				"ups.delay.start":               "30",
				"ups.load":                      "28",
				"ups.mfr":                       "CPS",
				"ups.model":                     "PR3000ERT2U",
				"ups.productid":                 "0601",
				"ups.realpower.nominal":         "3000",
				"ups.serial":                    "P11MQ2000041",
				"ups.status":                    "OL",
				"ups.test.result":               "No test initiated",
				"ups.timer.shutdown":            "0",
				"ups.timer.start":               "0",
				"ups.vendorid":                  "0764",
			},
		},
		{
			name: "cp1500",
			vars: map[string]string{
				"battery.charge":                "100",
				"battery.charge.low":            "10",
				"battery.charge.warning":        "20",
				"battery.mfr.date":              "CPS",
				"battery.runtime":               "4890",
				"battery.runtime.low":           "300",
				"battery.type":                  "PbAcid",
				"battery.voltage":               "24.0",
				"battery.voltage.nominal":       "24",
				"device.mfr":                    "CPS",
				"device.model":                  "CP1500EPFCLCD",
				"device.serial":                 "CRMNO2000312",
				"device.type":                   "ups",
				"driver.name":                   "usbhid-ups",
				"driver.parameter.bus":          "001",
				"driver.parameter.pollfreq":     "30",
				"driver.parameter.pollinterval": "2",
				"driver.parameter.port":         "auto",
				"driver.parameter.product":      "CP1500EPFCLCD",
				"driver.parameter.productid":    "0501",
				"driver.parameter.serial":       "CRMNO2000312",
				"driver.parameter.synchronous":  "no",
				"driver.parameter.vendor":       "CPS",
				"driver.parameter.vendorid":     "0764",
				"driver.version":                "2.7.4",
				"driver.version.data":           "CyberPower HID 0.4",
				"driver.version.internal":       "0.41",
				"input.transfer.high":           "260",
				"input.transfer.low":            "170",
				"input.voltage":                 "227.0",
				"input.voltage.nominal":         "230",
				"output.voltage":                "260.0",
				"ups.beeper.status":             "enabled",
				"ups.delay.shutdown":            "20",
				"ups.delay.start":               "30",
				"ups.load":                      "8",
				"ups.mfr":                       "CPS",
				"ups.model":                     "CP1500EPFCLCD",
				"ups.productid":                 "0501",
				"ups.realpower":                 "43",
				"ups.realpower.nominal":         "900",
				"ups.serial":                    "CRMNO2000312",
				"ups.status":                    "OL",
				"ups.test.result":               "No test initiated",
				"ups.timer.shutdown":            "-60",
				"ups.timer.start":               "-60",
				"ups.vendorid":                  "0764",
			},
		},
		{
			name: "cp1600",
			vars: map[string]string{
				"battery.charge":                "100",
				"battery.charge.low":            "10",
				"battery.charge.warning":        "50",
				"battery.runtime":               "1970",
				"battery.runtime.low":           "150",
				"battery.type":                  "PbAc",
				"battery.voltage":               "54.8",
				"battery.voltage.nominal":       "48.0",
				"device.mfr":                    "American Power Conversion",
				"device.model":                  "Smart-UPS X 1500",
				"device.serial":                 "****************",
				"device.type":                   "ups",
				"driver.name":                   "usbhid-ups",
				"driver.parameter.bus":          "001",
				"driver.parameter.pollfreq":     "30",
				"driver.parameter.pollinterval": "2",
				"driver.parameter.port":         "auto",
				"driver.parameter.product":      "Smart-UPS X 1500 FW:UPS 09.8 / ID=20",
				"driver.parameter.productid":    "0003",
				"driver.parameter.serial":       "****************",
				"driver.parameter.synchronous":  "auto",
				"driver.parameter.vendor":       "American Power Conversion",
				"driver.parameter.vendorid":     "051D",
				"driver.version":                "2.8.0",
				"driver.version.data":           "APC HID 0.98",
				"driver.version.internal":       "0.47",
				"driver.version.usb":            "libusb-1.0.26 (API: 0x1000109)",
				"ups.beeper.status":             "enabled",
				"ups.delay.shutdown":            "20",
				"ups.firmware":                  "UPS 09.8 / ID=20",
				"ups.mfr":                       "American Power Conversion",
				"ups.mfr.date":                  "2019/01/12",
				"ups.model":                     "Smart-UPS X 1500",
				"ups.productid":                 "0003",
				"ups.serial":                    "****************",
				"ups.status":                    "OL",
				"ups.timer.reboot":              "-1",
				"ups.timer.shutdown":            "-1",
				"ups.vendorid":                  "051d",
			},
		},
	}

	return upsUnits, nil
}

func TestCollector_Collect_upsStatusWhitespace(t *testing.T) {
	tests := map[string]struct {
		status  string
		wantOn  []string
		wantOff []string
	}{
		"single flag": {
			status:  "OL",
			wantOn:  []string{"OL"},
			wantOff: []string{"OB", "LB", "other"},
		},
		"leading space": {
			status:  " LB",
			wantOn:  []string{"LB"},
			wantOff: []string{"OL", "other"},
		},
		"repeated separator": {
			status:  "OL  CHRG",
			wantOn:  []string{"OL", "CHRG"},
			wantOff: []string{"OB", "other"},
		},
		"trailing space": {
			status:  "OL ",
			wantOn:  []string{"OL"},
			wantOff: []string{"OB", "other"},
		},
		"unknown flag still counts as other": {
			status:  "OL ALARM",
			wantOn:  []string{"OL", "other"},
			wantOff: []string{"OB", "LB"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := collectorWithConn(t, &mockUpsdConn{units: []upsUnit{{name: "ups1", vars: map[string]string{varUpsStatus: test.status}}}})
			require.NoError(t, collectCycle(t, collr))
			values := map[string]float64{}
			collr.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
				values[name] = value
			})
			for _, st := range test.wantOn {
				assert.Equal(t, 1.0, values["ups_status_"+strings.ToLower(st)])
			}
			for _, st := range test.wantOff {
				v, ok := values["ups_status_"+strings.ToLower(st)]
				require.True(t, ok)
				assert.Zero(t, v)
			}
		})
	}
}

func TestCollector_Power(t *testing.T) {
	for name, tc := range map[string]struct {
		vars  map[string]string
		watts float64
	}{
		"measured without load":          {map[string]string{varUpsRealPower: "42.5"}, 4250},
		"measured zero takes precedence": {map[string]string{varUpsRealPower: "0", varUpsLoad: "50", varUpsRealPowerNominal: "10"}, 0},
		"calculated":                     {map[string]string{varUpsLoad: "12.5", varUpsRealPowerNominal: "400"}, 5000},
		"missing rated power":            {map[string]string{varUpsLoad: "12"}, math.NaN()},
		"zero rated power":               {map[string]string{varUpsLoad: "12", varUpsRealPowerNominal: "0"}, math.NaN()},
		"malformed measurement":          {map[string]string{varUpsRealPower: "unknown", varUpsLoad: "30", varUpsRealPowerNominal: "100"}, math.NaN()},
		"infinite":                       {map[string]string{varUpsRealPower: "+Inf"}, math.NaN()},
		"overflows scaled integer":       {map[string]string{varUpsRealPower: "1e308"}, math.NaN()},
		"derived overflow":               {map[string]string{varUpsLoad: "1e250", varUpsRealPowerNominal: "1e250"}, math.NaN()},
	} {
		t.Run(name, func(t *testing.T) {
			tc.vars[varUpsStatus] = "OL"
			c := collectorWithConn(t, &mockUpsdConn{units: []upsUnit{{name: "ups", vars: tc.vars}}})
			require.NoError(t, collectCycle(t, c))
			var measured bool
			c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, v float64) {
				if name == "ups_load_usage_value" {
					measured = true
					if math.IsNaN(tc.watts) {
						assert.True(t, math.IsNaN(v))
					} else {
						assert.Equal(t, tc.watts, v)
					}
				}
			})
			require.True(t, measured)
		})
	}
}
