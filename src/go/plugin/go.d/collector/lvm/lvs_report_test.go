// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLVSReport(t *testing.T) {
	// Output of LVM 2.03.31 on a host with two volume groups named vg_lab, one of them inactive.
	hostReport, err := os.ReadFile("testdata/lvs-report.json")
	require.NoError(t, err)
	// Output of LVM 2.03.31 without one disk of vg_lab. Its pools are used by thin volumes, but their own volumes are
	// inactive. The kernel put all of them except healthy in fail mode. The pools of vg_labx are not in use.
	missingDiskReport, err := os.ReadFile("testdata/lvs-report-missing-disk.json")
	require.NoError(t, err)
	noThinPools, err := os.ReadFile("testdata/lvs-report-no-thin.json")
	require.NoError(t, err)

	tests := map[string]struct {
		output  string
		want    map[poolID]poolStatus
		wantErr bool
	}{
		"thin pools of a host": {
			output: string(hostReport),
			want: map[poolID]poolStatus{
				{vg: "vg_lab", lv: "cold"}:   {state: stateInactive},
				{vg: "vg_lab", lv: "pool.1"}: {state: stateHealthy, data: new(99.50), metadata: new(12.21)},
				{vg: "vg_lab", lv: "pool_1"}: {state: stateHealthy, data: new(0.0), metadata: new(10.84)},
			},
		},
		"pools used by thin volumes and a missing disk": {
			output: string(missingDiskReport),
			want: map[poolID]poolStatus{
				{vg: "vg_lab", lv: "failed"}:   {state: stateFailed},
				{vg: "vg_lab", lv: "healthy"}:  {state: stateHealthy, data: new(12.50), metadata: new(10.94)},
				{vg: "vg_lab", lv: "lost"}:     {state: stateFailed},
				{vg: "vg_lab", lv: "lostfail"}: {state: stateFailed},
				{vg: "vg_labx", lv: "failed"}:  {state: stateInactive},
				{vg: "vg_labx", lv: "healthy"}: {state: stateInactive},
			},
		},
		"inactive pool of the same name listed last": {
			output: lvsOutput(poolRow("vg", "pool", "42.00", "10.00"), inactivePoolRow("vg", "pool")),
			want: map[poolID]poolStatus{
				{vg: "vg", lv: "pool"}: {state: stateHealthy, data: new(42.0), metadata: new(10.0)},
			},
		},
		"inactive pool and thin volume with a missing disk": {
			output: lvsOutput(
				strings.Replace(inactivePoolRow("vg", "pool"), "twi---tz--", "twi---tzp-", 1),
				`{"vg_name":"vg", "lv_name":"thin", "lv_attr":"Vwi---tzp-", "data_percent":"", "pool_lv":"pool"}`,
			),
			want: map[poolID]poolStatus{
				{vg: "vg", lv: "pool"}: {state: statePartial},
			},
		},
		"used pool and an inactive pool of the same name": {
			output: lvsOutput(
				inactivePoolRow("vg", "pool"),
				strings.Replace(poolRow("vg", "pool", "42.00", "10.00"), "twi-aotz--", "twi---tz--", 1),
			),
			want: map[poolID]poolStatus{
				{vg: "vg", lv: "pool"}: {state: stateHealthy, data: new(42.0), metadata: new(10.0)},
			},
		},
		"failed pool and an inactive pool of the same name": {
			output: lvsOutput(
				inactivePoolRow("vg", "pool"),
				strings.Replace(failedPoolRow("vg", "pool"), "twi-aotzF-", "twi---tzF-", 1),
			),
			want: map[poolID]poolStatus{
				{vg: "vg", lv: "pool"}: {state: stateFailed},
			},
		},
		"one missing reading": {
			output: lvsOutput(poolRow("vg", "data", "42.00", ""), poolRow("vg", "metadata", "", "10.00")),
			want: map[poolID]poolStatus{
				{vg: "vg", lv: "data"}:     {state: stateHealthy, data: new(42.0)},
				{vg: "vg", lv: "metadata"}: {state: stateUnknown, metadata: new(10.0)},
			},
		},
		"no thin pools": {
			output: string(noThinPools),
			want:   map[poolID]poolStatus{},
		},
		"no logical volumes": {
			output: lvsOutput(),
			want:   map[poolID]poolStatus{},
		},
		"empty output": {
			output:  "",
			wantErr: true,
		},
		"not JSON": {
			output:  "LV VG Attr",
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseLVSReport([]byte(test.output))
			if test.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The known states have the attributes and the usage that LVM 2.03.31 printed for pools brought into each state.
func TestLogicalVolume_PoolState(t *testing.T) {
	tests := map[string]struct {
		attr        string
		dataPercent string
		want        poolState
	}{
		"healthy":                             {attr: "twi-aotz--", dataPercent: "0.00", want: stateHealthy},
		"inactive":                            {attr: "twi---tz--", want: stateInactive},
		"full":                                {attr: "twi-aotzD-", dataPercent: "100.00", want: stateOutOfData},
		"metadata read-only":                  {attr: "twi-aotzM-", dataPercent: "0.00", want: stateMetadataReadOnly},
		"metadata write failed":               {attr: "twi-cotzM-", dataPercent: "12.50", want: stateMetadataReadOnly},
		"failed":                              {attr: "twi-aotzF-", want: stateFailed},
		"missing disk":                        {attr: "twi-a-tzp-", dataPercent: "0.00", want: statePartial},
		"missing disk, inactive":              {attr: "twi---tzp-", want: statePartial},
		"missing disk, failed":                {attr: "twi-aotzp-", want: stateFailed},
		"missing disk, metadata write failed": {attr: "twi-cotzp-", dataPercent: "12.50", want: stateMetadataReadOnly},
		"active without usage":                {attr: "twi-aotz--", want: stateUnknown},
		"health not known to LVM":             {attr: "twi-aotzX-", want: stateUnknown},
		"attributes of another length than in lvs": {attr: "twi-a", want: stateUnknown},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			lv := logicalVolume{
				Attr:        test.attr,
				DataPercent: test.dataPercent,
			}
			assert.Equal(t, test.want, lv.poolState(lv.isRunning()))
		})
	}
}
