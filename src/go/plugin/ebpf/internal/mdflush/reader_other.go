// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package mdflush

import (
	"errors"
	"fmt"
	"runtime"
)

// Require reports that the native MD reader was excluded from this build.
func Require() error {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return fmt.Errorf("mdflush requires Linux amd64 or arm64 (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return errors.New("mdflush requires cgo and the netdata_ebpf_libbpf build tag")
}

// Open reports that the native MD reader was excluded from this build.
func Open() (Reader, error) {
	return nil, Require()
}
