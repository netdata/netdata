// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGPUInfo_PowerDraw(t *testing.T) {
	for name, tc := range map[string]struct {
		xml  string
		want string
	}{
		"older drivers": {
			xml: `<power_readings><power_draw>1 W</power_draw></power_readings>
			<gpu_power_readings><power_draw>2 W</power_draw></gpu_power_readings>`,
			want: "1 W",
		},
		"newer drivers": {
			xml: `<gpu_power_readings>
				<average_power_draw>4 W</average_power_draw>
				<instant_power_draw>3 W</instant_power_draw>
				<power_draw>2 W</power_draw>
			</gpu_power_readings>`,
			want: "2 W",
		},
		"instant before average": {
			xml: `<gpu_power_readings>
				<average_power_draw>4 W</average_power_draw>
				<instant_power_draw>3 W</instant_power_draw>
				<power_draw>[N/A]</power_draw>
			</gpu_power_readings>`,
			want: "3 W",
		},
		"only average": {
			xml: `<gpu_power_readings>
				<average_power_draw>4 W</average_power_draw>
				<instant_power_draw>N/A</instant_power_draw>
			</gpu_power_readings>`,
			want: "4 W",
		},
		"text instead of a number is skipped": {
			xml: `<power_readings><power_draw>[Unknown Error]</power_draw></power_readings>
			<gpu_power_readings><power_draw>2 W</power_draw></gpu_power_readings>`,
			want: "2 W",
		},
		"unavailable": {
			xml: "<power_readings><power_draw>N/A</power_draw></power_readings>",
		},
	} {
		t.Run(name, func(t *testing.T) {
			gpus, err := parseGPUs(gpuListing("<gpu>" + tc.xml + "</gpu>"))
			require.NoError(t, err)
			require.Len(t, gpus, 1)
			assert.Equal(t, tc.want, gpus[0].powerDraw())
		})
	}
}

func TestGPUInfo_MaxPCIeRate(t *testing.T) {
	for name, tc := range map[string]struct {
		generation, width string
		wantGB            float64 // per second
	}{
		"generation 1":         {generation: "1", width: "16x", wantGB: 3.875},
		"generation 2":         {generation: "2", width: "16x", wantGB: 7.875},
		"generation 3":         {generation: "3", width: "16x", wantGB: 15.629},
		"generation 4":         {generation: "4", width: "16x", wantGB: 31.383},
		"generation 5":         {generation: "5", width: "16x", wantGB: 62.890},
		"8 lanes":              {generation: "3", width: "8x", wantGB: 7.752},
		"unknown generation":   {generation: "N/A", width: "16x", wantGB: math.NaN()},
		"unknown width":        {generation: "3", width: "N/A", wantGB: math.NaN()},
		"link without a width": {generation: "3", width: "0x", wantGB: math.NaN()},
	} {
		t.Run(name, func(t *testing.T) {
			info := gpuInfo{
				MaxLinkGen:   tc.generation,
				MaxLinkWidth: tc.width,
			}
			assert.InDelta(t, tc.wantGB, info.maxPCIeRate()/1e9, 0.001)
		})
	}
}
