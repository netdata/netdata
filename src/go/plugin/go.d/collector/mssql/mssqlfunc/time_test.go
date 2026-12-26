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
