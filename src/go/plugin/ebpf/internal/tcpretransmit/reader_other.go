// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package tcpretransmit

import "errors"

func Open() (Reader, error) {
	return nil, errors.New("TCP retransmission tracing requires Linux amd64 or arm64, cgo and netdata_ebpf_libbpf")
}
