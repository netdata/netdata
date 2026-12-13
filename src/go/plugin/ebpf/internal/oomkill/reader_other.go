// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package oomkill

import "errors"

var errUnsupported = errors.New(
	"OOM victim probes require Linux amd64 or arm64, cgo and the netdata_ebpf_libbpf build tag",
)

func Open() (Reader, error) { return nil, errUnsupported }

func OpenScoped() (ScopedReader, error) { return nil, errUnsupported }
