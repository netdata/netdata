// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package filesystem

import (
	"errors"
	"fmt"
	"runtime"
)

func Open() (Reader, error) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return nil, fmt.Errorf("filesystem latency requires Linux amd64 or arm64 (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return nil, errors.New("filesystem latency requires cgo and the netdata_ebpf_libbpf build tag")
}
