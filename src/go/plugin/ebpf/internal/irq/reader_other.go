// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package irq

import "errors"

var errUnsupported = errors.New("IRQ probes require Linux amd64 or arm64, cgo and the netdata_ebpf_libbpf build tag")

func OpenSoftIRQ() (Reader, error)     { return nil, errUnsupported }
func OpenHardIRQ() (HardReader, error) { return nil, errUnsupported }
