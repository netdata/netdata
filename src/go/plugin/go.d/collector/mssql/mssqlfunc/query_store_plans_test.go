// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"encoding/base64"
	"testing"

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
