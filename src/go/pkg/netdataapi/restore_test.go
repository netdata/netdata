// SPDX-License-Identifier: GPL-3.0-or-later

package netdataapi

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTryCONFIGRESTORE(t *testing.T) {
	const id = "go.d:collector:sample:pair"
	var output bytes.Buffer
	api := New(&output)
	require.NoError(t, api.TryCONFIGRESTORE(id, "g1t2", math.MaxUint64))
	require.Equal(t, "CONFIG "+id+" restore-v1 g1t2 18446744073709551615\n\n", output.String())
	output.Reset()
	for name, tc := range map[string]struct {
		id, generation string
		revision       uint64
	}{
		"invalid job":        {id + "\n", "g1t2", 1},
		"empty generation":   {id, "", 1},
		"invalid generation": {id, "g1 t2", 1},
		"long generation":    {id, strings.Repeat("x", 64), 1},
		"missing revision":   {id, "g1t2", 0},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, api.TryCONFIGRESTORE(tc.id, tc.generation, tc.revision))
			require.Empty(t, output.String())
		})
	}
}
