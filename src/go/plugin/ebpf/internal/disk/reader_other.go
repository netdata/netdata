// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package disk

import (
	"errors"
	"fmt"
	"runtime"
)

// Open reports that the native disk latency reader was excluded from this build.
func Open() (Reader, error) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return nil, fmt.Errorf("disk latency requires Linux amd64 or arm64 (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return nil, errors.New("disk latency requires cgo and the netdata_ebpf_libbpf build tag")
}
