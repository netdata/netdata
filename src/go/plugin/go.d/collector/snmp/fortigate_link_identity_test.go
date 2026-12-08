// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/netdata/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp/ddsnmpcollector"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils/snmpmock"
)

func TestFortiGateProbeChartIdentity(t *testing.T) {
	const sdwanTable = "1.3.6.1.4.1.12356.101.4.9.2"
	const linkMonitorTable = "1.3.6.1.4.1.12356.101.4.8.2"
	pdus := make(map[string]gosnmp.VarBind)
	add := func(table string, row, column int, value gosnmp.Value) {
		oid := fmt.Sprintf("%s.1.%d.%d", table, column, row)
		pdus[oid] = gosnmp.VarBind{Name: oid, Value: value}
	}
	octets := func(s string) gosnmp.Value {
		return gosnmp.OctetStringValue([]byte(s))
	}
	// The wire row IDs and configured member sequences are independent.
	for _, row := range []struct {
		index     int
		member    uint32
		vdom      string
		ifName    string
		latency   string
		loss      string
		linkState int32
	}{
		{index: 1, member: 2, vdom: "root", ifName: "wan1", latency: "117.900", loss: "55.000", linkState: 0},
		{index: 2, member: 1, vdom: "root", ifName: "wan2", latency: "121.300", loss: "60.000", linkState: 1},
		{index: 3, member: 3, vdom: "root", latency: "111.200", loss: "65.000", linkState: 0},
		{index: 4, member: 2, vdom: "tenant", ifName: "wan1", latency: "12.700", loss: "2.000", linkState: 1},
	} {
		add(sdwanTable, row.index, 2, octets("internet"))
		add(sdwanTable, row.index, 3, gosnmp.Gauge32Value(row.member))
		add(sdwanTable, row.index, 4, gosnmp.IntegerValue(row.linkState))
		add(sdwanTable, row.index, 5, octets(row.latency))
		add(sdwanTable, row.index, 9, octets(row.loss))
		add(sdwanTable, row.index, 10, octets(row.vdom))
		if row.ifName != "" {
			add(sdwanTable, row.index, 14, octets(row.ifName))
		}
	}
	for i, vdom := range []string{"root", "tenant"} {
		add(linkMonitorTable, i+1, 2, octets("gateway"))
		add(linkMonitorTable, i+1, 4, octets([]string{"10.000", "21.000"}[i]))
		add(linkMonitorTable, i+1, 9, octets(vdom))
	}

	for _, tc := range []struct {
		table  string
		metric string
	}{
		{table: sdwanTable, metric: "fgVWLHealthCheckLinkLatency"},
		{table: linkMonitorTable, metric: "fgLinkMonitorLatency"},
	} {
		t.Run(tc.metric, func(t *testing.T) {
			profile, err := ddsnmp.LoadProfileByName("fortinet-fortigate")
			require.NoError(t, err)
			profile = stockIdentitySelectRow(t, profile, stockIdentityFixture{TableOID: tc.table, Metric: tc.metric})
			profile.Definition = profile.Definition.Clone()

			handler := snmpmock.NewMockSession(gomock.NewController(t))
			handler.EXPECT().BulkWalkAll(gomock.Any(), tc.table, gomock.Any()).DoAndReturn(
				func(_ context.Context, oid string, _ uint32) ([]gosnmp.VarBind, gosnmp.WalkEnd, error) {
					var result []gosnmp.VarBind
					for name, pdu := range pdus {
						if strings.HasPrefix(name, oid+".") {
							result = append(result, pdu)
						}
					}
					return result, gosnmp.WalkEnd{}, nil
				})
			handler.EXPECT().Get(gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ context.Context, oids []string) (*gosnmp.Message, error) {
					var result []gosnmp.VarBind
					for _, oid := range oids {
						if pdu, ok := pdus[strings.TrimPrefix(oid, ".")]; ok {
							result = append(result, pdu)
						}
					}
					return &gosnmp.Message{VarBinds: result}, nil
				}).MinTimes(1)
			acquisition := ddsnmpcollector.New(ddsnmpcollector.Config{
				Version:    gosnmp.Version2c,
				SnmpClient: handler,
				Profiles:   []*ddsnmp.Profile{profile},
				Log:        logger.New(),
			})
			c := newTestSNMPCollector()
			c.sysInfo = &snmputils.SysInfo{}

			var chartIDs map[string]bool
			for range 2 {
				collected, err := acquisition.Collect(t.Context())
				require.NoError(t, err)
				require.Len(t, collected, 1)
				samples := make(map[string]int64)
				c.collectProfileTableMetrics(samples, collected[0].Metrics)
				ids := make(map[string]bool)
				values := make(map[string]int64)
				for id, state := range c.tableMetricCharts {
					ids[id] = true
					chart := state.chart
					labels := chartLabels(chart)
					if tc.table == linkMonitorTable {
						require.Equal(t, "gateway", labels["link_monitor"])
						values[labels["link_monitor_vdom"]] = samples[chart.Dims[0].ID]
						continue
					}
					require.Equal(t, "internet", labels["sdwan_healthcheck"])
					key := labels["sdwan_vdom"] + "/" + labels["sdwan_member"] + "/" + labels["sdwan_interface"]
					for _, dim := range chart.Dims {
						values[chart.Ctx+"/"+key+"/"+dim.Name] = samples[dim.ID]
					}
				}
				if tc.table == linkMonitorTable {
					assert.Len(t, ids, 2)
					assert.Equal(t, map[string]int64{"root": 10, "tenant": 21}, values)
				} else {
					assert.Len(t, ids, 12)
					assert.Equal(t, map[string]int64{
						"snmp.device_prof_fgVWLHealthCheckLinkLatency/root/2/wan1/fgVWLHealthCheckLinkLatency":         117,
						"snmp.device_prof_fgVWLHealthCheckLinkLatency/root/1/wan2/fgVWLHealthCheckLinkLatency":         121,
						"snmp.device_prof_fgVWLHealthCheckLinkLatency/root/3//fgVWLHealthCheckLinkLatency":             111,
						"snmp.device_prof_fgVWLHealthCheckLinkLatency/tenant/2/wan1/fgVWLHealthCheckLinkLatency":       12,
						"snmp.device_prof_fgVWLHealthCheckLinkPacketLoss/root/2/wan1/fgVWLHealthCheckLinkPacketLoss":   55,
						"snmp.device_prof_fgVWLHealthCheckLinkPacketLoss/root/1/wan2/fgVWLHealthCheckLinkPacketLoss":   60,
						"snmp.device_prof_fgVWLHealthCheckLinkPacketLoss/root/3//fgVWLHealthCheckLinkPacketLoss":       65,
						"snmp.device_prof_fgVWLHealthCheckLinkPacketLoss/tenant/2/wan1/fgVWLHealthCheckLinkPacketLoss": 2,
						"snmp.device_prof_fgVWLHealthCheckLinkState/root/2/wan1/alive":                                 1,
						"snmp.device_prof_fgVWLHealthCheckLinkState/root/2/wan1/dead":                                  0,
						"snmp.device_prof_fgVWLHealthCheckLinkState/root/1/wan2/alive":                                 0,
						"snmp.device_prof_fgVWLHealthCheckLinkState/root/1/wan2/dead":                                  1,
						"snmp.device_prof_fgVWLHealthCheckLinkState/root/3//alive":                                     1,
						"snmp.device_prof_fgVWLHealthCheckLinkState/root/3//dead":                                      0,
						"snmp.device_prof_fgVWLHealthCheckLinkState/tenant/2/wan1/alive":                               0,
						"snmp.device_prof_fgVWLHealthCheckLinkState/tenant/2/wan1/dead":                                1,
					}, values)
				}
				if chartIDs != nil {
					assert.Equal(t, chartIDs, ids)
				}
				chartIDs = ids
			}
		})
	}
}
