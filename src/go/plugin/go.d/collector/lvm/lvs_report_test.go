// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLVSReport(t *testing.T) {
	// Output of LVM 2.03.31 on a host with two volume groups named vg_lab, one of them inactive.
	hostReport, err := os.ReadFile("testdata/lvs-report.json")
	require.NoError(t, err)
	noThinPools, err := os.ReadFile("testdata/lvs-report-no-thin.json")
	require.NoError(t, err)

	tests := map[string]struct {
		output  string
		want    map[poolID]poolUsage
		wantErr bool
	}{
		"thin pools of a host": {
			output: string(hostReport),
			want: map[poolID]poolUsage{
				{vg: "vg_lab", lv: "cold"}:   {},
				{vg: "vg_lab", lv: "pool.1"}: {data: new(99.50), metadata: new(12.21)},
				{vg: "vg_lab", lv: "pool_1"}: {data: new(0.0), metadata: new(10.84)},
			},
		},
		"inactive pool of the same name listed last": {
			output: lvsOutput(poolRow("vg", "pool", "42.00", "10.00"), poolRow("vg", "pool", "", "")),
			want: map[poolID]poolUsage{
				{vg: "vg", lv: "pool"}: {data: new(42.0), metadata: new(10.0)},
			},
		},
		"one missing reading": {
			output: lvsOutput(poolRow("vg", "data", "42.00", ""), poolRow("vg", "metadata", "", "10.00")),
			want: map[poolID]poolUsage{
				{vg: "vg", lv: "data"}:     {data: new(42.0)},
				{vg: "vg", lv: "metadata"}: {metadata: new(10.0)},
			},
		},
		"no thin pools": {
			output: string(noThinPools),
			want:   map[poolID]poolUsage{},
		},
		"no logical volumes": {
			output: lvsOutput(),
			want:   map[poolID]poolUsage{},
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
