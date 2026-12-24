// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"encoding/base64"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryStoreStatement_OptionID(t *testing.T) {
	for _, want := range []queryStoreStatement{
		{database: "shop", queryID: 1},
		{database: `it's "a" ] база,`, queryID: 1 << 40},
	} {
		got, ok := parseQueryStoreStatement(want.optionID())
		require.True(t, ok, want.database)
		assert.Equal(t, want, got)
	}
}

func TestParseQueryStoreStatement_Invalid(t *testing.T) {
	encode := func(text string) string { return base64.RawURLEncoding.EncodeToString([]byte(text)) }

	for name, id := range map[string]string{
		"not encoded":     `["shop",1]`,
		"no list":         encode(`"shop"`),
		"no query":        encode(`["shop"]`),
		"more than two":   encode(`["shop",1,2]`),
		"wrong types":     encode(`[1,"shop"]`),
		"no database":     encode(`["",1]`),
		"negative number": encode(`["shop",-1]`),
	} {
		t.Run(name, func(t *testing.T) {
			_, ok := parseQueryStoreStatement(id)
			assert.False(t, ok)
		})
	}
}

func TestFormatPeriod(t *testing.T) {
	start := time.Date(2026, 1, 1, 23, 30, 10, 0, time.UTC)

	assert.Equal(t, "2026-01-01 23:30 UTC", formatPeriod(start, start.Add(20*time.Second)))
	assert.Equal(t, "2026-01-01 23:30 to 23:45 UTC", formatPeriod(start, start.Add(15*time.Minute)))
	assert.Equal(t, "2026-01-01 23:30 to 2026-01-02 00:30 UTC", formatPeriod(start, start.Add(time.Hour)))
}
