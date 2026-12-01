// SPDX-License-Identifier: GPL-3.0-or-later

package fd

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
		open    string
		compat  bool
		err     string
	}{
		"prefer openat2 and attach distinct close wrappers": {
			symbols: `ffffffff81123400 T __ia32_sys_openat2
ffffffff81123500 T __ia32_sys_close
ffffffff81123600 T __x64_sys_close
ffffffff81123700 t do_sys_open
ffffffff81123800 t do_sys_openat2
`,
			open:   "do_sys_openat2",
			compat: true,
		},
		"attach listed compat wrapper with masked addresses": {
			symbols: `0000000000000000 t do_sys_openat2
0000000000000000 T __x64_sys_close
0000000000000000 T __ia32_sys_close
`,
			open:   "do_sys_openat2",
			compat: true,
		},
		"allow legacy open on kernels without the openat2 syscall": {
			symbols: `ffffffff81123400 t do_sys_open
ffffffff81123500 T __x64_sys_close
ffffffff81123600 T __ia32_sys_close [module]
ffffffff81123700 D __ia32_sys_close
ffffffff81123800 t do_sys_openat2 [module]
ffffffff81123900 D do_sys_openat2
`,
			open: "do_sys_open",
		},
		"reject legacy open on a kernel with the openat2 syscall": {
			symbols: `ffffffff81123400 t do_sys_open
ffffffff81123500 T __x64_sys_close
ffffffff81123600 T __x64_sys_openat2
`,
			err: "openat2 syscall requires the do_sys_openat2 kernel text symbol",
		},
		"require native close kernel text": {
			symbols: `ffffffff81123400 t do_sys_openat2
ffffffff81123500 T __x64_sys_close [module]
ffffffff81123600 D __x64_sys_close
ffffffff81123700 T __ia32_sys_close
ffffffff81123800 T close_fd
`,
			err: "no __x64_sys_close kernel text symbol",
		},
		"require a complete open helper": {
			symbols: `ffffffff81123400 t do_sys_openat2.cold
ffffffff81123500 T __x64_sys_close
`,
			err: "no do_sys_openat2 or do_sys_open kernel text symbol",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			targets, err := resolveTargets(strings.NewReader(tt.symbols))
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				assert.Empty(t, targets)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.open, targets.open)
			assert.Equal(t, tt.compat, targets.compatClose)
		})
	}
}

func TestResolveTargetsPropagatesReadError(t *testing.T) {
	readErr := errors.New("symbol table read failed")
	_, err := resolveTargets(iotest.ErrReader(readErr))
	require.ErrorIs(t, err, readErr)
}
