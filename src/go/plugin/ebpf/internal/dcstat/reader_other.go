// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || !cgo || !netdata_ebpf_libbpf

package dcstat

import "errors"

// Open attaches the CO-RE directory-cache probes.
func Open() (Reader, error) {
	return nil, errors.New("dcstat requires a Linux build with cgo and the netdata_ebpf_libbpf tag")
}
