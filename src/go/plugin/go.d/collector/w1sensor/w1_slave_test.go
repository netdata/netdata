// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTemperature(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		want    int64
		wantErr string
	}{
		"positive": {
			content: "17 01 4b 46 7f ff 0c 10 71 : crc=71 YES\n17 01 4b 46 7f ff 0c 10 71 t=12437\n",
			want:    124,
		},
		"negative, cut to tenths toward zero": {
			content: "crc YES\nvalue t=-1856\n",
			want:    -18,
		},
		"less than a tenth below zero": {
			content: "crc YES\nvalue t=-62\n",
			want:    0,
		},
		"sensor does not answer, kernel before 5.8": {
			content: "00 00 00 00 00 00 00 00 00 : crc=00 NO\n17 01 4b 46 7f ff 0c 10 71 t=0\n",
			wantErr: "failed reading in w1_slave",
		},
		"empty file": {
			wantErr: "no temperature in w1_slave",
		},
		"first line only": {
			content: "crc YES t=12437\n",
			wantErr: "no temperature in w1_slave",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := parseTemperature(strings.NewReader(tc.content))

			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseTemperature_ReadError(t *testing.T) {
	want := errors.New("no such device")

	_, err := parseTemperature(iotest.ErrReader(want))

	assert.ErrorIs(t, err, want)
}

func TestParseTemperature_ErrorsOmitContent(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		want  error
	}{
		"not a number": {
			value: "private_temperature_marker",
			want:  strconv.ErrSyntax,
		},
		"out of range": {
			value: "999999999999999999999999999999",
			want:  strconv.ErrRange,
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseTemperature(strings.NewReader("crc YES\nvalue t=" + tc.value + "\n"))

			require.ErrorIs(t, err, tc.want)
			collecttest.AssertErrorOmits(t, err, tc.value)
		})
	}
}
