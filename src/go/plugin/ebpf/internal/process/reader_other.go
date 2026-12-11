// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package process

import "errors"

var errUnsupported = errors.New("process probes require Linux amd64 or arm64, cgo and the netdata_ebpf_libbpf build tag")

// Open reports that the native process reader was excluded from this build.
func Open(bool) (Reader, error) { return nil, errUnsupported }

// OpenScoped reports that the native process reader was excluded from this build.
func OpenScoped(bool) (ScopedReader, error) { return nil, errUnsupported }
