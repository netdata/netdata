//go:build !linux || !cgo

// SPDX-License-Identifier: GPL-3.0-or-later

package pidshm

import "errors"

func Open(int) (Writer, error) {
	return nil, errors.ErrUnsupported
}
