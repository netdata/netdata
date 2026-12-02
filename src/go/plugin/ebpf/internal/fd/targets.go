// SPDX-License-Identifier: GPL-3.0-or-later

package fd

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

const (
	openAt2Target     = "do_sys_openat2"
	legacyOpenTarget  = "do_sys_open"
	nativeCloseTarget = "__x64_sys_close"
	compatCloseTarget = "__ia32_sys_close"
)

type probeTargets struct {
	open        string
	compatClose bool
}

func resolveTargets(symbols io.Reader) (probeTargets, error) {
	var hasOpenAt2, hasLegacyOpen, hasOpenAt2Syscall bool
	var hasNativeClose, hasCompatClose bool

	scanner := bufio.NewScanner(symbols)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		// Module symbols have a fourth field. All targets require kernel text.
		if len(fields) != 3 {
			continue
		}
		switch fields[1] {
		case "T", "t", "W", "w":
		default:
			continue
		}

		switch fields[2] {
		case openAt2Target:
			hasOpenAt2 = true
		case legacyOpenTarget:
			hasLegacyOpen = true
		case "__x64_sys_openat2", "__ia32_sys_openat2", "sys_openat2":
			hasOpenAt2Syscall = true
		case nativeCloseTarget:
			hasNativeClose = true
		case compatCloseTarget:
			hasCompatClose = true
		}
	}
	if err := scanner.Err(); err != nil {
		return probeTargets{}, fmt.Errorf("fd: read kernel symbols: %w", err)
	}

	var targets probeTargets
	switch {
	case hasOpenAt2:
		targets.open = openAt2Target
	case hasLegacyOpen && !hasOpenAt2Syscall:
		// The openat2 syscall bypasses do_sys_open on kernels that expose it.
		targets.open = legacyOpenTarget
	case hasOpenAt2Syscall:
		return probeTargets{}, fmt.Errorf("fd: openat2 syscall requires the %s kernel text symbol", openAt2Target)
	default:
		return probeTargets{}, fmt.Errorf("fd: no %s or %s kernel text symbol found", openAt2Target, legacyOpenTarget)
	}
	if !hasNativeClose {
		return probeTargets{}, fmt.Errorf("fd: no %s kernel text symbol found", nativeCloseTarget)
	}

	// The close wrappers read the file descriptor from different registers.
	// Their presence in kernel text is sufficient even with masked addresses.
	targets.compatClose = hasCompatClose
	return targets, nil
}
