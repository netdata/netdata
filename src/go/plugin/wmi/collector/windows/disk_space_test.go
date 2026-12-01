// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestReadDisks(t *testing.T) {
	for name, tc := range map[string]struct {
		rows       queryResult
		want       []diskSpace
		wantUsable bool
	}{
		"labels as the native Windows Agent writes them": {
			rows: fixtureRows(
				map[string]any{
					"DeviceID":           "C:",
					"Size":               uint64(500),
					"FreeSpace":          uint64(200),
					"FileSystem":         "ReFS",
					"VolumeSerialNumber": "00c0ffee",
					"Access":             uint16(0),
				},
				map[string]any{"DeviceID": "D:", "Size": "100", "FreeSpace": "100"},
			),
			want: []diskSpace{
				{
					mountPoint:   "C:",
					fileSystem:   "ReFS",
					serialNumber: "0xC0FFEE",
					avail: sample{
						value: 200,
						valid: true,
					},
					used: sample{
						value: 300,
						valid: true,
					},
				},
				{
					mountPoint:   "D:",
					fileSystem:   "unknown",
					serialNumber: "0x0",
					avail: sample{
						value: 100,
						valid: true,
					},
					used: sample{
						value: 0,
						valid: true,
					},
				},
			},
			wantUsable: true,
		},
		"read-only drives are left out": {
			rows: fixtureRows(
				map[string]any{"DeviceID": "E:", "Size": uint64(100), "FreeSpace": uint64(0), "Access": "1"},
			),
			wantUsable: true,
		},
		"no drive reports free space": {
			rows: fixtureRows(map[string]any{"DeviceID": "C:", "Size": uint64(100)}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readDisks(tc.rows.rows))
			assert.Equal(t, tc.want, o.drives)
		})
	}
}
