// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package fd

import (
	"errors"
	"fmt"
	"runtime"
)

// Open attaches the CO-RE file descriptor probes.
func Open(bool) (Reader, error) {
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return nil, fmt.Errorf(
			"fd requires Linux amd64 or arm64 for the ring-buffer probes (built for %s/%s)",
			runtime.GOOS,
			runtime.GOARCH,
		)
	}
	return nil, errors.New("fd requires cgo and the netdata_ebpf_libbpf build tag")
}
