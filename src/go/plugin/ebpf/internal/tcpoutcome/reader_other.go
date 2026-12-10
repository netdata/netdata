// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package tcpoutcome

import "errors"

// Open requires a native build with the embedded TCP observer.
func Open() (Reader, error) {
	return nil, errors.New("TCP outcome tracing requires Linux amd64 or arm64, cgo and netdata_ebpf_libbpf")
}
