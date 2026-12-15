// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"errors"
	"fmt"
	"maps"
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

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			config: New().Config,
		},
		"fails when 'address' option not set": {
			config: Config{
				Address: "",
			},
			wantFail: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(t.Context()))
			} else {
				assert.NoError(t, collr.Init(t.Context()))
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		conn     mockUpsdConn
		wantFail bool
	}{
		"three UPSs": {
			conn: mockUpsdConn{
				units: fixtureUnits(),
			},
		},
		"only rated power": {
			conn: mockUpsdConn{
				units: []upsUnit{{name: "lab", vars: map[string]string{varUpsRealPowerNominal: "800"}}},
			},
		},
		"empty inventory": {
			conn:     mockUpsdConn{},
			wantFail: true,
		},
		"only unreadable readings": {
			conn: mockUpsdConn{
				units: []upsUnit{{name: "lab", vars: map[string]string{varUpsLoad: "unknown"}}},
			},
			wantFail: true,
		},
		"connection failure": {
			conn: mockUpsdConn{
				units:        fixtureUnits(),
				errOnConnect: true,
			},
			wantFail: true,
		},
		"authentication failure": {
			conn: mockUpsdConn{
				units:             fixtureUnits(),
				errOnAuthenticate: true,
			},
			wantFail: true,
		},
		"list failure": {
			conn: mockUpsdConn{
				units:         fixtureUnits(),
				errOnUpsUnits: true,
			},
			wantFail: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := newTestCollector(t, &test.conn)
			collr.Username, collr.Password = "user", "pass"

			if test.wantFail {
				assert.Error(t, collr.Check(t.Context()))
			} else {
				assert.NoError(t, collr.Check(t.Context()))
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	collr := newTestCollector(t, &mockUpsdConn{
		units: append(fixtureUnits(), fullUnit()),
	})

	require.NoError(t, collectCycle(t, collr))

	want := map[string]map[string]float64{
		"lab.ups": withStatus(map[string]float64{
			"battery_charge_value":           8975,
			"battery_runtime_value":          30100,
			"battery_voltage_value":          2541,
			"battery_voltage_nominal_value":  2400,
			"input_voltage_value":            23056,
			"input_voltage_nominal_value":    23000,
			"input_current_value":            375,
			"input_current_nominal_value":    500,
			"input_frequency_value":          4997,
			"input_frequency_nominal_value":  5000,
			"output_voltage_value":           22812,
			"output_voltage_nominal_value":   22000,
			"output_current_value":           225,
			"output_current_nominal_value":   400,
			"output_frequency_value":         5995,
			"output_frequency_nominal_value": 6000,
			"ups_load_value":                 1234,
			"ups_output_power_value":         12575,
			"ups_temperature_value":          2750,
		}, "OL", "CHRG", "other"),
		"pr3000": withStatus(map[string]float64{
			"battery_charge_value":          10000,
			"battery_runtime_value":         110800,
			"battery_voltage_value":         5990,
			"battery_voltage_nominal_value": 4800,
			"input_voltage_value":           22500,
			"input_voltage_nominal_value":   23000,
			"output_voltage_value":          22500,
			"ups_load_value":                2800,
			"ups_output_power_value":        84000,
		}, "OL"),
		"cp1500": withStatus(map[string]float64{
			"battery_charge_value":          10000,
			"battery_runtime_value":         489000,
			"battery_voltage_value":         2400,
			"battery_voltage_nominal_value": 2400,
			"input_voltage_value":           22700,
			"input_voltage_nominal_value":   23000,
			"output_voltage_value":          26000,
			"ups_load_value":                800,
			"ups_output_power_value":        4300,
		}, "OL"),
		"cp1600": withStatus(map[string]float64{
			"battery_charge_value":          10000,
			"battery_runtime_value":         197000,
			"battery_voltage_value":         5480,
			"battery_voltage_nominal_value": 4800,
		}, "OL"),
	}
	assert.Equal(t, want, seriesByUPS(collr))
	collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Collect_StatusFlags(t *testing.T) {
	tests := map[string]struct {
		status  string
		wantSet []string
	}{
		"single flag":                  {status: "OL", wantSet: []string{"OL"}},
		"several flags":                {status: "OB LB DISCHRG", wantSet: []string{"OB", "LB", "DISCHRG"}},
		"leading space":                {status: " LB", wantSet: []string{"LB"}},
		"repeated separator":           {status: "OL  CHRG", wantSet: []string{"OL", "CHRG"}},
		"trailing space":               {status: "OL ", wantSet: []string{"OL"}},
		"unknown flag sets other":      {status: "OL ALARM", wantSet: []string{"OL", "other"}},
		"unknown flags set other once": {status: "OL ALARM TEST", wantSet: []string{"OL", "other"}},
		"no flags":                     {status: "", wantSet: nil},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			unit := upsUnit{
				name: "ups",
				vars: map[string]string{varUpsStatus: test.status},
			}
			collr := newTestCollector(t, &mockUpsdConn{
				units: []upsUnit{unit},
			})

			require.NoError(t, collectCycle(t, collr))

			got := seriesByUPS(collr)["ups"]
			maps.DeleteFunc(got, func(name string, _ float64) bool { return !strings.HasPrefix(name, "ups_status_") })
			assert.Equal(t, withStatus(map[string]float64{}, test.wantSet...), got)
		})
	}
}

func TestCollector_Collect_MissingStatusIsAGap(t *testing.T) {
	unit := upsUnit{
		name: "ups",
		vars: map[string]string{varUpsLoad: "10"},
	}
	collr := newTestCollector(t, &mockUpsdConn{
		units: []upsUnit{unit},
	})

	require.NoError(t, collectCycle(t, collr))

	var statuses int
	for name, value := range seriesByUPS(collr)["ups"] {
		if strings.HasPrefix(name, "ups_status_") {
			statuses++
			assert.True(t, math.IsNaN(value), name)
		}
	}
	assert.Equal(t, len(statusFlags), statuses)
}

func TestCollector_Collect_OutputPower(t *testing.T) {
	tests := map[string]struct {
		vars      map[string]string
		wantWatts float64 // in hundredths; NaN is a gap
	}{
		"measured without load": {
			vars:      map[string]string{varUpsRealPower: "42.5"},
			wantWatts: 4250,
		},
		"measured zero takes precedence": {
			vars:      map[string]string{varUpsRealPower: "0", varUpsLoad: "50", varUpsRealPowerNominal: "10"},
			wantWatts: 0,
		},
		"calculated from load and rated power": {
			vars:      map[string]string{varUpsLoad: "12.5", varUpsRealPowerNominal: "400"},
			wantWatts: 5000,
		},
		"missing rated power": {
			vars:      map[string]string{varUpsLoad: "12"},
			wantWatts: math.NaN(),
		},
		"zero rated power": {
			vars:      map[string]string{varUpsLoad: "12", varUpsRealPowerNominal: "0"},
			wantWatts: math.NaN(),
		},
		"malformed measurement": {
			vars:      map[string]string{varUpsRealPower: "unknown", varUpsLoad: "30", varUpsRealPowerNominal: "100"},
			wantWatts: math.NaN(),
		},
		"infinite": {
			vars:      map[string]string{varUpsRealPower: "+Inf"},
			wantWatts: math.NaN(),
		},
		"overflows scaled integer": {
			vars:      map[string]string{varUpsRealPower: "1e308"},
			wantWatts: math.NaN(),
		},
		"derived overflow": {
			vars:      map[string]string{varUpsLoad: "1e250", varUpsRealPowerNominal: "1e250"},
			wantWatts: math.NaN(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			test.vars[varUpsStatus] = "OL"
			collr := newTestCollector(t, &mockUpsdConn{
				units: []upsUnit{{name: "ups", vars: test.vars}},
			})

			require.NoError(t, collectCycle(t, collr))

			got, ok := seriesByUPS(collr)["ups"]["ups_output_power_value"]
			require.True(t, ok)
			if math.IsNaN(test.wantWatts) {
				assert.True(t, math.IsNaN(got), "want a gap, got %v", got)
			} else {
				assert.Equal(t, test.wantWatts, got)
			}
		})
	}
}

func TestCollector_Reconnect(t *testing.T) {
	tests := map[string]struct {
		conn          mockUpsdConn
		wantReconnect bool
	}{
		"transport failure": {
			conn: mockUpsdConn{
				units:         fixtureUnits(),
				errOnUpsUnits: true,
			},
			wantReconnect: true,
		},
		"authentication failure": {
			conn: mockUpsdConn{
				units:             fixtureUnits(),
				errOnAuthenticate: true,
			},
			wantReconnect: true,
		},
		"NUT command failure keeps the connection": {
			conn: mockUpsdConn{
				units:                fixtureUnits(),
				commandErrOnUpsUnits: true,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := &test.conn
			collr := newTestCollector(t, conn)
			collr.Username, collr.Password = "user", "pass"

			require.Error(t, collectCycle(t, collr))
			assert.Equal(t, test.wantReconnect, conn.calledDisconnect)

			conn.errOnUpsUnits, conn.commandErrOnUpsUnits, conn.errOnAuthenticate = false, false, false
			conn.calledConnect, conn.calledAuthenticate = false, false
			require.NoError(t, collectCycle(t, collr))
			assert.Equal(t, test.wantReconnect, conn.calledConnect)
			assert.Equal(t, test.wantReconnect, conn.calledAuthenticate)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	require.NotPanics(t, func() { New().Cleanup(t.Context()) })

	conn := &mockUpsdConn{
		units: fixtureUnits(),
	}
	collr := newTestCollector(t, conn)
	require.NoError(t, collectCycle(t, collr))

	collr.Cleanup(t.Context())
	assert.True(t, conn.calledDisconnect)

	conn.calledDisconnect = false
	collr.Cleanup(t.Context())
	assert.False(t, conn.calledDisconnect, "a second Cleanup has no connection to close")
}

func newTestCollector(t *testing.T, conn upsdConn) *Collector {
	t.Helper()
	collr := New()
	collr.newUpsdConn = func(Config) upsdConn { return conn }
	require.NoError(t, collr.Init(t.Context()))
	return collr
}

// collectCycle runs Collect inside a metric-store cycle and commits it on success, as the job runtime does.
func collectCycle(t *testing.T, collr *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(collr.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := collr.Collect(t.Context()); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// seriesByUPS returns the committed flattened series, by UPS name and series name.
func seriesByUPS(collr *Collector) map[string]map[string]float64 {
	series := make(map[string]map[string]float64)
	collr.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
			ups, _ := labels.Get("ups_name")
			if series[ups] == nil {
				series[ups] = make(map[string]float64)
			}
			series[ups][name] = value
		})
	return series
}

// withStatus adds every ups_status series to readings, with the given flags set.
func withStatus(readings map[string]float64, set ...string) map[string]float64 {
	for _, flag := range statusFlags {
		readings["ups_status_"+strings.ToLower(flag)] = 0
	}
	for _, flag := range set {
		readings["ups_status_"+strings.ToLower(flag)] = 1
	}
	return readings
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
	return m.units, nil
}

// fixtureUnits returns three UPSs as real drivers report them: load with rated power only, measured power, and
// neither.
func fixtureUnits() []upsUnit {
	return []upsUnit{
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
}
