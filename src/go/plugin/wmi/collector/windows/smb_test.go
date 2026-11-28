// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

func TestReadSMBServer(t *testing.T) {
	for name, tc := range map[string]struct {
		rows       queryResult
		wantServer [len(smbServerCounters)]sample
		wantUsable bool
	}{
		"WinRM text and a malformed value": {
			rows: fixtureRows(map[string]any{"ServerSessions": "2", "ErrorsLogon": "malformed"}),
			wantServer: smbServerValues(map[string]sample{
				"ServerSessions": {value: 2, valid: true},
			}),
			wantUsable: true,
		},
		"no usable counter": {
			rows: fixtureRows(map[string]any{"ServerSessions": "malformed"}),
		},
		"more than one row": {
			rows: fixtureRows(smbServerRow(), smbServerRow()),
		},
		"no row": {
			rows: fixtureRows(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readSMBServer(tc.rows.rows))
			assert.Equal(t, tc.wantServer, o.smbServer)
		})
	}
}

func TestReadSMBShares(t *testing.T) {
	for name, tc := range map[string]struct {
		rows       queryResult
		wantShares []smbShare
		wantUsable bool
	}{
		// A host whose Server service shares nothing.
		"no instance": {
			rows:       fixtureRows(),
			wantUsable: true,
		},
		"_Total only": {
			rows:       fixtureRows(map[string]any{"Name": "_Total", "TreeConnectCount": uint64(1)}),
			wantUsable: true,
		},
		"a share with a usable value": {
			rows: fixtureRows(
				map[string]any{"Name": `\\*\ADMIN$`, "TreeConnectCount": "malformed"},
				map[string]any{"Name": `\\*\C$`, "TreeConnectCount": "1", "SentBytesPersec": "malformed"},
				map[string]any{"TreeConnectCount": uint64(2)},
			),
			wantShares: []smbShare{
				{
					name: `\\*\C$`,
					values: smbShareValues(map[string]sample{
						"TreeConnectCount": {value: 1, valid: true},
					}),
				},
			},
			wantUsable: true,
		},
		"no share with a usable value": {
			rows: fixtureRows(
				map[string]any{"Name": `\\*\C$`, "TreeConnectCount": "malformed"},
				map[string]any{"Name": "_Total", "TreeConnectCount": uint64(1)},
			),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readSMBShares(tc.rows.rows))
			assert.Equal(t, tc.wantShares, o.smbShares)
		})
	}
}

// smbServerValues places samples, by property, where readSMBServer stores them.
func smbServerValues(values map[string]sample) [len(smbServerCounters)]sample {
	var samples [len(smbServerCounters)]sample
	for property, value := range values {
		samples[slices.IndexFunc(smbServerCounters[:], func(c rawCounter) bool { return c.property == property })] = value
	}
	return samples
}

// smbShareValues places samples, by property, where readSMBShares stores them.
func smbShareValues(values map[string]sample) [len(smbShareCounters)]sample {
	var samples [len(smbShareCounters)]sample
	for property, value := range values {
		samples[slices.IndexFunc(smbShareCounters[:], func(c rawCounter) bool { return c.property == property })] = value
	}
	return samples
}

// TestCollector_SMBShareCountersFeedNativeDimensions checks that each SMB
// Server Shares counter reaches the native chart dimension that reads it, per
// share (src/collectors/windows.plugin/perflib-smb.c, smb_share_charts and
// smb_share_traffic_chart).
func TestCollector_SMBShareCountersFeedNativeDimensions(t *testing.T) {
	native := map[string]nativeDimension{
		"CurrentOpenFileCount":   {"smb.server_shares_current_open_file_count", "open"},
		"WriteRequestsPersec":    {"smb.server_shares_write_requests", "writes"},
		"ReadRequestsPersec":     {"smb.server_shares_read_requests", "reads"},
		"MetadataRequestsPersec": {"smb.server_shares_metadata_requests", "metadata"},
		"FilesOpenedPersec":      {"smb.server_shares_files_opened", "opened"},
		"TreeConnectCount":       {"smb.server_shares_tree_connects", "connects"},
		"ReceivedBytesPersec":    {"smb.server_shares_traffic", "received"},
		"SentBytesPersec":        {"smb.server_shares_traffic", "sent"},
	}
	want := make(map[string]map[nativeDimension]float64)
	for _, row := range validQueryResults()[querySMBShares].rows {
		name := row["name"].(string)
		if name == "_Total" {
			continue
		}
		// The plugin protocol sends backslashes in label values as slashes.
		share := strings.ReplaceAll(name, `\`, "/")
		want[share] = make(map[nativeDimension]float64)
		for property, dimension := range native {
			want[share][dimension] = fixtureNumber(t, row[strings.ToLower(property)])
		}
	}

	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: timedQueryResults(),
			}, nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})
		output := collect(c.UpdateEvery)
		samples := parseSamples(t, output)

		got := make(map[string]map[nativeDimension]float64)
		for id, chart := range parseCharts(t, output) {
			if !strings.HasPrefix(chart.context, "smb.") {
				continue
			}
			share := chart.labels["share"]
			if got[share] == nil {
				got[share] = make(map[nativeDimension]float64)
			}
			for dimension, value := range samples[id] {
				got[share][nativeDimension{chart.context, dimension}] = value
			}
		}
		assert.Equal(t, want, got)
	})
}

// TestCollector_SMBServerCountersReachCharts checks that each Server counter
// reaches exactly one SMB server chart dimension, unscaled: as a rate for the
// counts since the Server service started, and as is for the two point values,
// which Microsoft describes as the number of sessions currently active and of
// files currently open (Win32_PerfRawData_PerfNet_Server).
func TestCollector_SMBServerCountersReachCharts(t *testing.T) {
	pointValues := map[string]bool{
		"ServerSessions": true,
		"FilesOpen":      true,
	}
	// Every value of smbServerRow is distinct, so a value names its counter.
	row := smbServerRow()
	properties := make(map[float64]string, len(row))
	for property, value := range row {
		properties[fixtureNumber(t, value)] = property
	}

	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: timedQueryResults(),
			}, nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})
		output := collect(c.UpdateEvery)
		samples := parseSamples(t, output)

		reached := make(map[string][]string)
		for id, chart := range parseCharts(t, output) {
			if !strings.HasPrefix(chart.context, "wmi.smb_server_") {
				continue
			}
			for _, dimension := range chart.dimensions {
				where := chart.context + " " + dimension.name
				value, ok := samples[id][dimension.name]
				require.True(t, ok, "%s has no value", where)
				property, ok := properties[value]
				require.True(t, ok, "%s shows %v, no Server counter's value", where, value)
				reached[property] = append(reached[property], where)

				algorithm := "incremental"
				if pointValues[property] {
					algorithm = "absolute"
				}
				assert.Equal(t, algorithm, dimension.algorithm, where)
				assert.Equal(t, 1, max(dimension.multiplier, -dimension.multiplier), where)
				assert.Equal(t, 1, dimension.divisor, where)
			}
		}
		for property := range row {
			assert.Len(t, reached[property], 1, "%s reaches %v", property, reached[property])
		}
	})
}
