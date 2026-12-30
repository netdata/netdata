// SPDX-License-Identifier: GPL-3.0-or-later

package ddsnmpcollector

import (
	"context"
	"strings"
	"testing"

	"github.com/netdata/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils/snmpmock"
)

// The fixtures are the rows these profiles read, unchanged, from the captures of real devices in LibreNMS
// tests/snmpsim at 92f75c89d4e04278eff559596bb65ef7c9fcc40b.
func TestCollector_Collect_IndustrialSwitches_FromLibreNMSFixtures(t *testing.T) {
	moxa := func(power1, power2 string) map[string]string {
		return map[string]string{
			"power1InputStatus": power1,
			"power2InputStatus": power2,
			"brokenStatusRing1": "na",
			"brokenStatusRing2": "na",
		}
	}
	for name, test := range map[string]struct {
		sysObjectID string
		profile     string
		states      map[string]string
		values      map[string]int64
	}{
		// The second power supply of this switch had failed.
		"hirschmann_classic_health": {
			sysObjectID: "1.3.6.1.4.1.248.14.10.41",
			profile:     "hirschmann-classic-switch.yaml",
			states:      map[string]string{"hmPSState/1": "ok", "hmPSState/2": "failed"},
			values: map[string]int64{
				"cpu.usage": 42, "hmTemperature": 43, "memory.used": 27112 * 1024, "memory.free": 21857 * 1024,
			},
		},
		"hirschmann_ms4128_health": {
			sysObjectID: "1.3.6.1.4.1.248.14.10.10",
			profile:     "hirschmann-classic-switch.yaml",
			states: map[string]string{
				"hmPSState/1": "ok", "hmPSState/2": "ok", "hmRS2OperMode": "redundancy_manager_inactive",
			},
			values: map[string]int64{"cpu.usage": 0, "hmTemperature": 36, "memory.used": 0, "memory.free": 0},
		},
		"siemens_scalance_xc206_health": {
			sysObjectID: "1.3.6.1.4.1.4329.6.1.2.1.2",
			profile:     "siemens-scalance.yaml",
			states: map[string]string{
				"snMspsFaultState": "no_fault", "snMspsPowerSupply1State": "active", "snMspsPowerSupply2State": "inactive",
				"snMspsDiagnosticsTemperatureStatus/0": "ok", "snMspsDiagnosticsTemperatureStatus/1": "ok",
				"snMspsDiagnosticsTemperatureStatus/2": "ok",
			},
			values: map[string]int64{
				"snMspsDiagnosticsTemperatureValue/0": 35, "snMspsDiagnosticsTemperatureValue/1": 30,
				"snMspsDiagnosticsTemperatureValue/2": 41,
			},
		},
		"siemens_scalance_sc646_health": {
			sysObjectID: "1.3.6.1.4.1.4329.6.1.2.3",
			profile:     "siemens-scalance.yaml",
			states: map[string]string{
				"snMspsFaultState": "no_fault", "snMspsPowerSupply1State": "active", "snMspsPowerSupply2State": "active",
			},
		},
		"moxa_eds_510e_health": {
			sysObjectID: "1.3.6.1.4.1.8691.7.84",
			profile:     "moxa-eds-510e.yaml",
			states:      moxa("present", "not_present"),
		},
		"moxa_eds_528e_health": {
			sysObjectID: "1.3.6.1.4.1.8691.7.142",
			profile:     "moxa-eds-528e.yaml",
			states:      moxa("present", "not_present"),
		},
		"moxa_eds_g512e_health": {
			sysObjectID: "1.3.6.1.4.1.8691.7.70",
			profile:     "moxa-eds-g512e.yaml",
			states:      moxa("present", "present"),
		},
		"moxa_eds_p506e_health": {
			sysObjectID: "1.3.6.1.4.1.8691.7.162",
			profile:     "moxa-eds-p506e.yaml",
			states:      map[string]string{"power1InputStatus": "not_present", "power2InputStatus": "present"},
			values:      map[string]int64{"cpu.usage": 27, "memory.used": 30818816, "memory.free": 36290028},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctrl, mockHandler := setupMockSession(t)
			defer ctrl.Finish()
			pdus := loadSnmprecPDUs(t, "librenms/"+name+".snmprec")
			expectFixtureAgent(mockHandler, pdus)
			expectFixtureGets(mockHandler, pdus)

			results, err := New(Config{
				Version:     gosnmp.Version2c,
				MaxOIDs:     10,
				SnmpClient:  mockHandler,
				Profiles:    []*ddsnmp.Profile{matchedProfileByFile(t, test.sysObjectID, test.profile)},
				Log:         logger.New(),
				SysObjectID: test.sysObjectID,
			}).Collect(context.Background())
			require.NoError(t, err)
			require.Len(t, results, 1)

			states, values := map[string]string{}, map[string]int64{}
			for _, m := range results[0].Metrics {
				key := m.Name
				for _, tag := range []string{"power_supply_index", "fan_index", "sensor_index"} {
					if v, ok := m.Tags[tag]; ok {
						key += "/" + v
					}
				}
				if len(m.MultiValue) == 0 {
					values[key] = m.Value
					continue
				}
				for state, active := range m.MultiValue {
					if active == 1 {
						states[key] = state
					}
				}
			}
			assert.Equal(t, test.states, states)
			if test.values == nil {
				test.values = map[string]int64{}
			}
			assert.Equal(t, test.values, values)
		})
	}
}

// expectFixtureGets answers like an agent: an object that the capture does not have does not exist.
func expectFixtureGets(mockHandler *snmpmock.MockSession, pdus []gosnmp.VarBind) {
	values := make(map[string]gosnmp.VarBind, len(pdus))
	for _, pdu := range pdus {
		values[strings.Trim(pdu.Name, ".")] = pdu
	}
	mockHandler.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(func(_ context.Context, oids []string) (*gosnmp.Message, error) {
		msg := &gosnmp.Message{}
		for _, oid := range oids {
			pdu, ok := values[strings.Trim(oid, ".")]
			if !ok {
				pdu = createPDU(oid, gosnmp.NoSuchObject, nil)
			}
			msg.VarBinds = append(msg.VarBinds, pdu)
		}
		return msg, nil
	}).AnyTimes()
}
