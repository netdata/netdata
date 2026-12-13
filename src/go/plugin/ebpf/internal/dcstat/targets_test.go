// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"errors"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveTargets(t *testing.T) {
	tests := map[string]struct {
		symbols string
		want    string
		err     string
	}{
		"prefer exact builtin text": {
			symbols: `0000000000000000 t lookup_fast.isra.0
0000000000000000 T d_lookup
0000000000000000 t lookup_fast
`,
			want: "lookup_fast",
		},
		"accept compiler clone": {
			symbols: `0000000000000000 t lookup_fast.isra.0.cold
0000000000000000 t lookup_fast.part.0
0000000000000000 t lookup_fast_cache
0000000000000000 t lookup_fast.constprop.0.isra.1
0000000000000000 t lookup_fast [fs_module]
0000000000000000 D lookup_fast
0000000000000000 T d_lookup
`,
			want: "lookup_fast.constprop.0.isra.1",
		},
		"require lookup_fast": {
			symbols: `0000000000000000 t lookup_fast.cold
0000000000000000 t lookup_fast.isra.0 [fs_module]
0000000000000000 T d_lookup
`,
			err: "no lookup_fast kernel text symbol",
		},
		"require exact builtin return target": {
			symbols: `0000000000000000 t lookup_fast
0000000000000000 T d_lookup [fs_module]
0000000000000000 D d_lookup
0000000000000000 t d_lookup.isra.0
`,
			err: "no d_lookup kernel text symbol",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			target, err := resolveTargets(strings.NewReader(tt.symbols))
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				assert.Empty(t, target)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, target)
		})
	}
}

func TestResolveTargetsPropagatesReadError(t *testing.T) {
	readErr := errors.New("symbol table read failed")
	_, err := resolveTargets(iotest.ErrReader(readErr))
	require.ErrorIs(t, err, readErr)
}
