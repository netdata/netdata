//go:build !linux || !cgo || !netdata_ebpf_libbpf

// SPDX-License-Identifier: GPL-3.0-or-later

package pidshm

import "errors"

// MaxRows is the fixed capacity accepted by the v6 consumers.
const MaxRows = 32768

func Open(int) (Writer, error) {
	return nil, errors.ErrUnsupported
}
