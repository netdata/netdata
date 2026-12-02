// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && !amd64 && !arm64 && cgo && netdata_ebpf_libbpf

package cachestat

func openDirectProbes(_ [4]probe, _ bool) (Reader, error) {
	return nil, nil
}
