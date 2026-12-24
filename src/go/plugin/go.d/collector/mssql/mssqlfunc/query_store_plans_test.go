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

func TestGroupPlans(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 1, 1, 10, minute, 0, 0, time.UTC) }

	shapes := groupPlans([]queryPlanShape{
		{hash: "0x01", planIDs: []int64{9}, compiled: at(5), forced: true, forceFailures: 2, forceReason: "NO_INDEX"},
		{hash: "0x02", planIDs: []int64{3}, compiled: at(1), runs: 1, duration: 50, first: at(2), last: at(2)},
		{
			hash:     "0x01",
			planIDs:  []int64{4},
			compiled: at(2),
			runs:     2,
			duration: 30,
			cpu:      20,
			reads:    8,
			rows:     6,
			first:    at(3),
			last:     at(4),
		},
		{hash: "0x03", planIDs: []int64{5}, compiled: at(3)},
		{
			hash:     "0x01",
			planIDs:  []int64{7},
			compiled: at(4),
			runs:     1,
			duration: 40,
			cpu:      10,
			reads:    1,
			rows:     1,
			first:    at(1),
			last:     at(9),
		},
	})

	assert.Equal(t, []queryPlanShape{
		{
			hash:          "0x01",
			planIDs:       []int64{4, 7, 9},
			compiled:      at(2),
			forced:        true,
			forceFailures: 2,
			forceReason:   "NO_INDEX",
			runs:          3,
			duration:      70,
			cpu:           30,
			reads:         9,
			rows:          7,
			first:         at(1),
			last:          at(9),
		},
		{hash: "0x02", planIDs: []int64{3}, compiled: at(1), runs: 1, duration: 50, first: at(2), last: at(2)},
		{hash: "0x03", planIDs: []int64{5}, compiled: at(3)},
	}, shapes)
	assert.Equal(
		t,
		"58% of time · 23.33 ms mean · 3 runs · 2026-01-01 10:01 to 10:09 UTC · plan 9 · forced",
		shapes[0].label(120, 9),
	)
	assert.Equal(t, "no recorded runs · plan 5", shapes[2].label(120, 5))
}

func TestFormatPeriod(t *testing.T) {
	start := time.Date(2026, 1, 1, 23, 30, 10, 0, time.UTC)

	assert.Equal(t, "2026-01-01 23:30 UTC", formatPeriod(start, start.Add(20*time.Second)))
	assert.Equal(t, "2026-01-01 23:30 to 23:45 UTC", formatPeriod(start, start.Add(15*time.Minute)))
	assert.Equal(t, "2026-01-01 23:30 to 2026-01-02 00:30 UTC", formatPeriod(start, start.Add(time.Hour)))
}
