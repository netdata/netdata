// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package socket

import (
	"errors"
	"fmt"
	"runtime"
)

// Open loads the embedded host socket probes and attaches them to the kernel.
func Open() (Reader, error) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return nil, fmt.Errorf("socket requires Linux amd64 or arm64 (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return nil, errors.New("socket requires cgo and the netdata_ebpf_libbpf build tag")
}
