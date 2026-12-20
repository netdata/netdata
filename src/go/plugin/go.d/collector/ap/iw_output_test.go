// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseIwDev(t *testing.T) {
	for name, tc := range map[string]struct {
		output  []byte
		want    []accessPoint
		wantErr bool
	}{
		"access points in the order listed": {
			output: readFile(t, "testdata/iw_dev_ap.txt"),
			want: []accessPoint{
				{
					device: "wlp1s0",
					ssid:   "testing",
				},
				{
					device: "wlp1s1",
					ssid:   "testing",
				},
			},
		},
		"spaces in SSID": {
			output: readFile(t, "testdata/iw_dev_ap_ssid_with_spaces.txt"),
			want: []accessPoint{
				{
					device: "wlp1s0",
					ssid:   "My AP 1",
				},
			},
		},
		"managed interface only": {
			output: readFile(t, "testdata/iw_dev_managed.txt"),
		},
		"interface line without a name": {
			output:  []byte("Interface\n"),
			wantErr: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			aps, err := parseIwDev(tc.output)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, aps)
		})
	}
}
