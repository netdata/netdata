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
			symbols: `ffffffff81123300 T sys_close
ffffffff81123400 T __ia32_sys_openat2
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
ffffffff81123710 T sys_close [module]
ffffffff81123720 D sys_close
ffffffff81123730 T SyS_close
ffffffff81123800 T close_fd
`,
			err: "no __x64_sys_close or sys_close kernel text symbol",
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
			targets, err := resolveTargets(strings.NewReader(tt.symbols), "amd64")
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
				assert.Empty(t, targets)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.open, targets.open)
			assert.Equal(t, "__x64_sys_close", targets.close)
			if tt.compat {
				assert.Equal(t, "__ia32_sys_close", targets.compatClose)
			} else {
				assert.Empty(t, targets.compatClose)
			}
		})
	}
}

func TestResolveTargetsLegacyClose(t *testing.T) {
	const legacy = "0 T sys_close\n0 T SyS_close\n0 t do_sys_open\n"
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			targets, err := resolveTargets(strings.NewReader(legacy), arch)
			require.NoError(t, err)
			assert.Equal(t, probeTargets{open: "do_sys_open", close: "sys_close"}, targets)
		})
	}
}

func TestResolveTargetsARM64(t *testing.T) {
	const symbols = "0 T sys_close\n0 T __arm64_sys_close\n0 T __arm64_sys_openat2\n0 t do_sys_open\n"
	targets, err := resolveTargets(strings.NewReader(symbols+"0 t do_sys_openat2\n"), "arm64")
	require.NoError(t, err)
	assert.Equal(t, probeTargets{open: "do_sys_openat2", close: "__arm64_sys_close"}, targets)

	_, err = resolveTargets(strings.NewReader(symbols), "arm64")
	require.ErrorContains(t, err, "openat2 syscall requires the do_sys_openat2 kernel text symbol")

	_, err = resolveTargets(strings.NewReader("0 t do_sys_openat2\n0 T __x64_sys_close\n"), "arm64")
	require.ErrorContains(t, err, "no __arm64_sys_close or sys_close kernel text symbol")
}

func TestResolveTargetsPropagatesReadError(t *testing.T) {
	readErr := errors.New("symbol table read failed")
	_, err := resolveTargets(iotest.ErrReader(readErr), "amd64")
	require.ErrorIs(t, err, readErr)
}
