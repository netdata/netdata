// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestRecordedTimeRange_ExclusiveUpperBound(t *testing.T) {
	now := time.Unix(1800000000, 500000000)
	for name, tc := range map[string]struct {
		args   []string
		before time.Time
	}{
		"omitted":            {},
		"through now":        {args: []string{"before:0"}},
		"relative":           {[]string{"before:-1"}, time.Unix(1799999999, 0)},
		"this second":        {[]string{"before:1800000000"}, time.Unix(1800000000, 0)},
		"server clock ahead": {[]string{"before:1800000002"}, time.Unix(1800000002, 0)},
	} {
		t.Run(name, func(t *testing.T) {
			params, err := funcapi.ParseRawParams(funcapi.RawMethodRequest{Args: tc.args})
			require.NoError(t, err)
			_, before, err := recordedTimeRange(params, now)
			require.NoError(t, err)
			assert.Equal(t, tc.before, before)
		})
	}
}

func TestEventFileCreated(t *testing.T) {
	want := time.Date(2026, 12, 22, 20, 24, 37, 721_000_000, time.UTC)
	assert.Equal(t, want, eventFileCreated(`C:\Logs\nd_0_134424446777210000.xel`))
	assert.Zero(t, eventFileCreated("nd.xel"))
}

func TestEventFileReadTarget(t *testing.T) {
	tests := map[string]struct {
		configured string
		wantPath   string
		wantPrefix string
	}{
		"absolute .xel uses the generated rollover suffix": {
			configured: `C:\Logs\netdata_errors.xel`,
			wantPath:   `C:\Logs\netdata_errors_0_*.xel`,
			wantPrefix: `netdata_errors_0_`,
		},
		"bare name uses the generated rollover suffix": {
			configured: "netdata_errors.xel",
			wantPath:   "netdata_errors_0_*.xel",
			wantPrefix: "netdata_errors_0_",
		},
		"name without extension uses the generated rollover suffix": {
			configured: "netdata_errors",
			wantPath:   "netdata_errors_0_*.xel",
			wantPrefix: "netdata_errors_0_",
		},
		"https target uses a wildcard-free blob prefix": {
			configured: "https://storage.example/container/netdata_errors.xel",
			wantPath:   "https://storage.example/container/netdata_errors_0_",
			wantPrefix: "netdata_errors_0_",
		},
		"http target uses a wildcard-free blob prefix": {
			configured: "http://storage.example/container/netdata_errors.xel",
			wantPath:   "http://storage.example/container/netdata_errors_0_",
			wantPrefix: "netdata_errors_0_",
		},
		"surrounding whitespace is trimmed": {
			configured: "  netdata_errors.xel  ",
			wantPath:   "netdata_errors_0_*.xel",
			wantPrefix: "netdata_errors_0_",
		},
		"empty stays empty": {
			configured: "   ",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			target := eventFileReadTarget(tc.configured)
			assert.Equal(t, tc.wantPath, target.filePath)
			assert.Equal(t, tc.wantPrefix, target.filePrefix)
		})
	}
}
