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
	ia32CloseTarget   = "__ia32_sys_close"
	legacyCloseTarget = "sys_close"
)

type probeTargets struct {
	open        string
	close       string
	compatClose string
}

func resolveTargets(symbols io.Reader, arch string) (probeTargets, error) {
	var nativeClose string
	switch arch {
	case "amd64":
		nativeClose = "__x64_sys_close"
	case "arm64":
		// Native and AArch32 callers share the same close wrapper.
		nativeClose = "__arm64_sys_close"
	default:
		return probeTargets{}, fmt.Errorf("fd: unsupported architecture %s", arch)
	}
	var hasOpenAt2, hasLegacyOpen, hasOpenAt2Syscall bool
	var hasNativeClose, hasIA32Close, hasLegacyClose bool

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
		case "__x64_sys_openat2", "__ia32_sys_openat2", "__arm64_sys_openat2", "sys_openat2":
			hasOpenAt2Syscall = true
		case nativeClose:
			hasNativeClose = true
		case ia32CloseTarget:
			hasIA32Close = true
		case legacyCloseTarget:
			hasLegacyClose = true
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
	switch {
	case hasNativeClose:
		targets.close = nativeClose
		if arch == "amd64" && hasIA32Close {
			targets.compatClose = ia32CloseTarget
		}
	case hasLegacyClose:
		// Before architecture-specific wrappers, native and compat callers shared sys_close.
		targets.close = legacyCloseTarget
	default:
		return probeTargets{}, fmt.Errorf("fd: no %s or %s kernel text symbol found", nativeClose, legacyCloseTarget)
	}
	return targets, nil
}
