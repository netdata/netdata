// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package syscalls

import "errors"

var errUnsupported = errors.New("syscall probes require Linux amd64 or arm64, cgo and the netdata_ebpf_libbpf build tag")

func OpenMount() (Reader, error)        { return nil, errUnsupported }
func OpenSync([]string) (Reader, error) { return nil, errUnsupported }
