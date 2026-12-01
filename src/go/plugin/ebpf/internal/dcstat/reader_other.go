// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || !amd64 || !cgo || !netdata_ebpf_libbpf

package dcstat

import (
	"errors"
	"fmt"
	"runtime"
)

// Open attaches the CO-RE directory-cache probes.
func Open(bool) (Reader, error) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return nil, fmt.Errorf("dcstat requires Linux amd64 for the released ring-buffer probes (built for %s/%s)", runtime.GOOS, runtime.GOARCH)
	}
	return nil, errors.New("dcstat requires cgo and the netdata_ebpf_libbpf build tag")
}
