// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || !cgo || !netdata_ebpf_libbpf

package cachestat

import "errors"

// Open attaches the base CO-RE page-cache probes.
func Open(collectPIDs bool) (Reader, error) {
	return nil, errors.New("cachestat requires a Linux build with cgo and the netdata_ebpf_libbpf tag")
}
